package com.mininas.client.data.repo

import android.content.ContentResolver
import android.net.Uri
import com.mininas.client.data.api.ApiProvider
import com.mininas.client.data.api.ApiResponse
import com.mininas.client.data.api.UploadInitRequest
import com.mininas.client.data.api.UploadInitResult
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.TimeoutCancellationException
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitAll
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.sync.Semaphore
import kotlinx.coroutines.sync.withPermit
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import okhttp3.MediaType
import okhttp3.MediaType.Companion.toMediaTypeOrNull
import okhttp3.RequestBody
import okio.BufferedSink
import retrofit2.HttpException
import java.io.IOException
import java.io.InputStream
import java.util.concurrent.atomic.AtomicLong
import kotlin.coroutines.coroutineContext

/**
 * 分片 / 断点续传上传器，对应服务端的 PUT 协议
 * (`/api/upload/init` → `/part/{index}` → `/complete`)。
 *
 * 为什么不用单请求整包上传：
 *  1. Cloudflare 免费/Pro 对单个请求体有 100MB 上限，大视频直接失败；
 *  2. 单条 TCP 流在高 RTT 链路上填不满带宽，8MB 分片并行才跑得起来；
 *  3. 整包上传失败就得从 0 重来，而分片只重传失败的那一片——服务端按
 *     upload_id 记住哪些片已经落盘，续传时 [resumeUploadId] 带回去即可。
 *
 * 分片从 ContentResolver 按偏移流式读取（[RangedStreamRequestBody]），
 * 不在本地生成临时文件：一部 4GB 的视频拷一份到 App 私有目录既慢又占空间。
 *
 * 进度是「整份文件的字节比例」，不是「当前分片比例」——并行上传时后者
 * 没有意义。
 */
class ChunkedUploader(private val apiProvider: ApiProvider) {

    /** 服务端落盘结果。[duplicate] 为 true 表示命中去重，磁盘上没有新文件。 */
    data class Result(val size: Long, val duplicate: Boolean)

    /**
     * 分片走宽松超时的上传客户端（见 [ApiProvider.upload]）：通用的 60s
     * 响应超时会让慢链路上每一个多兆分片都死在自己身上，真正的单片上限
     * 由 [partTimeoutMs] 按速率换算。
     */
    private val api get() = apiProvider.upload

    /**
     * 上传 [uri] 指向的文件到 [dirPath]。
     *
     * @param resumeUploadId 上一轮中断时留下的会话 id；服务端据此跳过已落盘分片。
     * @param onSession 会话建立后回调一次，调用方应把 id 落盘以便下一轮续传。
     * @param onProgress 整份文件的字节进度（0..1），可能在多个线程被调用。
     */
    suspend fun upload(
        dirPath: String,
        contentResolver: ContentResolver,
        uri: Uri,
        fileName: String,
        size: Long,
        mimeType: String? = null,
        resumeUploadId: String? = null,
        onProgress: ((Float) -> Unit)? = null,
        onSession: ((String) -> Unit)? = null,
    ): Result = withContext(Dispatchers.IO) {
        val mediaType = mimeType?.toMediaTypeOrNull()
        val session = initSession(dirPath, fileName, size, resumeUploadId)
        onSession?.invoke(session.uploadId)

        // 分片尺寸以服务端返回为准：续传会话里已写入的分片是按老尺寸排的，
        // 客户端擅自改成别的尺寸会让所有偏移错位。
        val chunkSize = session.chunkSize.takeIf { it > 0 } ?: CHUNK_SIZE
        val total = if (size <= 0) 0 else ((size + chunkSize - 1) / chunkSize).toInt()

        val done = session.uploaded.filter { it in 0 until total }.toHashSet()
        val written = AtomicLong(done.sumOf { lengthOf(it, size, chunkSize) })
        onProgress?.invoke(fraction(written.get(), size))

        val missing = (0 until total).filter { it !in done }
        if (missing.isNotEmpty()) {
            // 单个文件内部的并行度：4 条流足够把家用上行跑满，再多只会
            // 让每个流都变慢，还额外消耗服务端的连接。
            val gate = Semaphore(PART_CONCURRENCY)
            coroutineScope {
                missing
                    .map { index ->
                        async {
                            gate.withPermit {
                                uploadPart(
                                    uploadId = session.uploadId,
                                    index = index,
                                    offset = index.toLong() * chunkSize,
                                    length = lengthOf(index, size, chunkSize),
                                    contentResolver = contentResolver,
                                    uri = uri,
                                    mediaType = mediaType,
                                    written = written,
                                    size = size,
                                    onProgress = onProgress,
                                )
                            }
                        }
                    }
                    .awaitAll()
            }
        }

        val completed = api.uploadComplete(session.uploadId).unwrap()
        Result(size = completed.size, duplicate = completed.duplicate)
    }

    private suspend fun initSession(
        dirPath: String,
        fileName: String,
        size: Long,
        resumeUploadId: String?,
    ): UploadInitResult {
        val request = UploadInitRequest(
            path = dirPath,
            name = fileName,
            uploadId = resumeUploadId ?: "",
            size = size,
            chunkSize = CHUNK_SIZE,
        )
        if (resumeUploadId != null) {
            // 会话过期、文件大小变了、服务端清过 uploads 目录——都只能重新开始。
            // 这种情况不向上升级成失败，直接开一个全新会话；但 401 必须往外抛，
            // 否则会把「登录失效」退化成两次无用请求。
            val resumed = runCatching { api.uploadInit(request) }
            val value = resumed.getOrNull()
            if (value != null && value.ok && value.data != null) return value.data
            val error = resumed.exceptionOrNull()
            if (error is HttpException && error.code() == 401) throw error
        }
        return api.uploadInit(request.copy(uploadId = "")).unwrap()
    }

    private suspend fun uploadPart(
        uploadId: String,
        index: Int,
        offset: Long,
        length: Long,
        contentResolver: ContentResolver,
        uri: Uri,
        mediaType: MediaType?,
        written: AtomicLong,
        size: Long,
        onProgress: ((Float) -> Unit)?,
    ) {
        var lastError: Throwable? = null

        repeat(PART_ATTEMPTS) { attempt ->
            coroutineContext.ensureActive()
            val attemptBytes = AtomicLong(0)
            try {
                val body = RangedStreamRequestBody(contentResolver, uri, offset, length, mediaType) { delta ->
                    attemptBytes.addAndGet(delta)
                    val total = written.addAndGet(delta)
                    onProgress?.invoke(fraction(total, size))
                }
                withTimeout(partTimeoutMs(length)) {
                    api.uploadPart(uploadId, index, body).requireOk()
                }
                return
            } catch (e: TimeoutCancellationException) {
                // 单个分片超时不是整轮取消：把本片已计入的进度退回去再重试。
                // ensureActive() 用来区分「父作用域真的被取消」——那种情况下
                // 这里会直接抛出，不会把取消当成可重试的失败。
                coroutineContext.ensureActive()
                written.addAndGet(-attemptBytes.get())
                lastError = e
                delay(backoffMs(attempt))
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                written.addAndGet(-attemptBytes.get())
                lastError = e
                // 401 重试没有意义，交给上层中止整轮同步。
                if (e is HttpException && e.code() == 401) throw e
                delay(backoffMs(attempt))
            }
        }

        throw IOException(
            "分片 $index 重试 $PART_ATTEMPTS 次仍失败：${lastError?.message ?: "未知错误"}",
            lastError,
        )
    }

    private fun fraction(done: Long, total: Long): Float =
        if (total <= 0) 1f else (done.toFloat() / total).coerceIn(0f, 1f)

    private fun lengthOf(index: Int, size: Long, chunkSize: Long): Long {
        val start = index.toLong() * chunkSize
        if (start >= size) return 0
        return minOf(chunkSize, size - start)
    }

    /**
     * 单片超时预算。按「最低可接受速率」换算而不是给一个固定值：
     * 固定 5 分钟正是旧实现里大文件永远传不完的原因（慢链路下 8MB
     * 可能要 4 分钟，整包 2GB 则永远超时）。
     */
    private fun partTimeoutMs(length: Long): Long =
        PART_MIN_BUDGET_MS + length * 1000 / PART_MIN_RATE_BPS

    private fun backoffMs(attempt: Int): Long = 1_000L shl attempt

    companion object {
        /** 与服务端默认分片一致；服务端会在响应里回传实际值。 */
        const val CHUNK_SIZE: Long = 8L * 1024 * 1024

        /** 单个文件内部的分片并行度。 */
        private const val PART_CONCURRENCY = 4

        private const val PART_ATTEMPTS = 3

        /** 单片固定预算部分：覆盖建连 + TLS + 服务端 rename 的抖动。 */
        private const val PART_MIN_BUDGET_MS = 60_000L

        /** 低于这个速率（32KB/s × 4 路）就不值得继续等了。 */
        private const val PART_MIN_RATE_BPS = 32L * 1024
    }
}

/** 只关心 ok 字段的响应（分片写入成功时服务端不带 data）。 */
private fun ApiResponse<*>.requireOk() {
    if (!ok) throw ApiException(error ?: "请求失败")
}

/**
 * 从 [uri] 的 [offset] 处开始读 [length] 个字节作为请求体。
 *
 * OkHttp 在重试时会重新调用 [writeTo]，所以每次调用都重新打开输入流。
 * Content-Length 是已知的，这点很重要：分块传输（chunked）会让服务端
 * 无法在写入前校验分片长度。
 */
private class RangedStreamRequestBody(
    private val contentResolver: ContentResolver,
    private val uri: Uri,
    private val offset: Long,
    private val length: Long,
    private val mediaType: MediaType?,
    private val onBytes: (Long) -> Unit,
) : RequestBody() {

    override fun contentType(): MediaType? = mediaType

    override fun contentLength(): Long = length

    override fun writeTo(sink: BufferedSink) {
        val input = contentResolver.openInputStream(uri)
            ?: throw IOException("无法打开输入流: $uri")
        input.use { stream ->
            skipFully(stream, offset)
            val buffer = ByteArray(IO_BUFFER)
            var remaining = length
            while (remaining > 0) {
                val want = minOf(buffer.size.toLong(), remaining).toInt()
                val read = stream.read(buffer, 0, want)
                if (read < 0) {
                    throw IOException("源文件在偏移 ${offset + (length - remaining)} 处提前结束")
                }
                sink.write(buffer, 0, read)
                remaining -= read
                onBytes(read.toLong())
            }
        }
    }

    companion object {
        private const val IO_BUFFER = 64 * 1024

        /**
         * 跳到指定偏移。文件类 provider 的 skip 走 lseek，是 O(1)；少数
         * provider 返回管道流，skip 只返回 0，此时退化成读取丢弃。
         */
        private fun skipFully(input: InputStream, offset: Long) {
            var remaining = offset
            while (remaining > 0) {
                val skipped = input.skip(remaining)
                if (skipped > 0) {
                    remaining -= skipped
                } else if (input.read() < 0) {
                    throw IOException("无法定位到偏移 $offset")
                } else {
                    remaining--
                }
            }
        }
    }
}
