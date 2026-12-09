package com.mininas.client.data.api

import retrofit2.converter.kotlinx.serialization.asConverterFactory
import kotlinx.serialization.json.Json
import okhttp3.Dispatcher
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.logging.HttpLoggingInterceptor
import retrofit2.Retrofit
import java.util.concurrent.TimeUnit

/**
 * Owns the singleton [ApiService] instance and rebuilds it whenever the user
 * changes the server URL. The OkHttp client (and its [AuthInterceptor]) is
 * preserved across URL changes so that the auth header keeps being applied.
 */
class ApiProvider(
    private val tokenProvider: () -> String?,
    /**
     * Invoked with the token that produced a 401, and only when that token is
     * still the current one — see [AuthInterceptor] for why the identity check
     * matters.
     */
    private val onAuthError: ((expiredToken: String) -> Unit)? = null,
) {
    private val json: Json = Json {
        ignoreUnknownKeys = true
        coerceInputValues = true
        explicitNulls = false
    }

    private val authInterceptor = AuthInterceptor(
        tokenProvider = tokenProvider,
        onSessionExpired = { token -> onAuthError?.invoke(token) },
    )
    private var fallbackInterceptor: FallbackInterceptor? = null

    /**
     * 同步上传会同时占用多条到同一主机的连接（3 个文件 × 4 个分片，最坏
     * 12 条）。OkHttp 默认 `maxRequestsPerHost = 5`，超出的请求会在本地
     * 队列里等待，而调用方的分片超时预算把排队时间也算在内——于是「还没
     * 发出去」被当成「传得太慢」，触发无谓重试。上限调高让并发真正落到
     * 网络上；[uploadOkHttp] 通过 newBuilder 共用这一个 dispatcher。
     */
    private val dispatcher = Dispatcher().apply {
        maxRequests = MAX_CONCURRENT_REQUESTS
        maxRequestsPerHost = MAX_CONCURRENT_REQUESTS
    }

    private val okHttp: OkHttpClient = OkHttpClient.Builder()
        .dispatcher(dispatcher)
        .connectTimeout(15, TimeUnit.SECONDS)
        .readTimeout(60, TimeUnit.SECONDS)
        .writeTimeout(120, TimeUnit.SECONDS)
        .addInterceptor(GzipRequestInterceptor())
        .addInterceptor(authInterceptor)
        .addInterceptor(HttpLoggingInterceptor().apply {
            level = HttpLoggingInterceptor.Level.BASIC
        })
        .build()

    /**
     * Uploads get their own client with far looser timeouts.
     *
     * The generic client's 60s readTimeout applies to the response *after* a
     * request body has been written. For a multi-megabyte file on a slow link
     * (the NAS is also reachable over a public tunnel) the response can take
     * minutes, so every large upload died with SocketTimeoutException before
     * the server could answer — 60s was shorter than the transfer itself.
     *
     * The real per-file cap is enforced by the caller
     * ([com.mininas.client.sync.SyncEngine]) with a size-aware withTimeout, so
     * these values only need to be generous enough not to fire first.
     */
    private val uploadOkHttp: OkHttpClient = okHttp.newBuilder()
        .connectTimeout(20, TimeUnit.SECONDS)
        .readTimeout(UPLOAD_TIMEOUT_MINUTES, TimeUnit.MINUTES)
        .writeTimeout(UPLOAD_TIMEOUT_MINUTES, TimeUnit.MINUTES)
        .build()

    fun setFallbackInterceptor(urlSelector: ServerUrlSelector) {
        fallbackInterceptor = FallbackInterceptor(urlSelector, this)
        // The services were already built before this call (MiniNasApp creates
        // the provider first), so rebuild both clients to pick it up.
        if (currentNormalizedUrl.isNotBlank()) updateBaseUrl(currentNormalizedUrl, force = true)
    }

    @Volatile
    var current: ApiService = build("http://localhost:8080/", okHttp)
        private set

    /** Same API surface, but backed by the loose-timeout upload client. */
    @Volatile
    var upload: ApiService = build("http://localhost:8080/", uploadOkHttp)
        private set

    /**
     * The normalized base URL currently in use, or empty if never set. Used to
     * skip no-op rebuilds in [updateBaseUrl].
     */
    @Volatile
    private var currentNormalizedUrl: String = ""

    /**
     * Rebuilds the Retrofit services against a new base URL. Safe to call from
     * the main thread; existing in-flight requests keep using the old client.
     *
     * No-op when [rawUrl] normalizes to the same value already in use — this
     * is important because [com.mininas.client.data.api.ServerUrlSelector]
     * emits its effective URL as a flow that may re-emit the same value.
     */
    fun updateBaseUrl(rawUrl: String, force: Boolean = false) {
        val normalized = normalize(rawUrl)
        if (normalized.isBlank()) return
        if (!force && normalized == currentNormalizedUrl) return
        current = build(normalized, okHttp)
        upload = build(normalized, uploadOkHttp)
        currentNormalizedUrl = normalized
    }

    private fun build(baseUrl: String, baseClient: OkHttpClient): ApiService {
        val url = if (baseUrl.endsWith("/")) baseUrl else "$baseUrl/"
        val clientBuilder = baseClient.newBuilder()
        fallbackInterceptor?.let { clientBuilder.addInterceptor(it) }
        return Retrofit.Builder()
            .baseUrl(url)
            .client(clientBuilder.build())
            .addConverterFactory(json.asConverterFactory("application/json".toMediaType()))
            .build()
            .create(ApiService::class.java)
    }

    companion object {
        /** Uploads may need this long before the server answers (see [uploadOkHttp]). */
        private const val UPLOAD_TIMEOUT_MINUTES = 10L

        /** 全局并发上限；贴着 12 条上传流再留出普通查询的余量。 */
        private const val MAX_CONCURRENT_REQUESTS = 32

        /**
         * Normalizes user-entered server URLs:
         * - defaults to `http://` when no scheme is present
         * - strips trailing slash
         * - strips any path component (we only want the origin)
         */
        fun normalize(input: String): String {
            var s = input.trim()
            if (s.isBlank()) return ""
            if (!s.contains("://")) s = "http://$s"
            // Keep scheme + host + port only; drop any path the user pasted.
            val schemeEnd = s.indexOf("://") + 3
            val pathStart = s.indexOf('/', schemeEnd)
            if (pathStart > 0) s = s.substring(0, pathStart)
            return s.trimEnd('/')
        }
    }
}
