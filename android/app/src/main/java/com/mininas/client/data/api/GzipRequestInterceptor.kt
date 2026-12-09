package com.mininas.client.data.api

import okhttp3.Interceptor
import okhttp3.MediaType
import okhttp3.RequestBody
import okhttp3.Response
import okio.Buffer
import okio.BufferedSink
import okio.GzipSink
import okio.buffer

/**
 * 给「待传清单」这类大 JSON 请求体做 gzip。
 *
 * 同步前要问远端「这些文件是不是都已经有了」，请求体随待传文件数线性增长。
 * 实测 5000 个文件是 220KB，量不大但全走客户端上行，而清单几乎全是重复的
 * 文件名与数字，gzip 后只剩 1.7%（220,026 B → 3,859 B）。这是这一轮里唯一
 * 一个体积随规模增长的上行请求，因此单独压它。
 *
 * 只按路径匹配 [MATCH_PATH]，不按 content-type 泛化：上传的 body 是流式的，
 * 一旦先 `writeTo(Buffer)` 就会把整份文件读进内存——那正是要避免的事。
 */
class GzipRequestInterceptor : Interceptor {

    override fun intercept(chain: Interceptor.Chain): Response {
        val request = chain.request()
        if (!request.url.encodedPath.endsWith(MATCH_PATH)) return chain.proceed(request)

        val body = request.body ?: return chain.proceed(request)
        // 已经压过的（比如重试时复用了同一个 Request）不再压第二次。
        if (request.header("Content-Encoding") != null) return chain.proceed(request)

        // 序列化后的原始字节。Retrofit 生成的 body 可以重复写，但我们仍以
        // 这份 buffer 为准，避免同一 body 被写两遍得到不同结果。
        val raw = Buffer().also { body.writeTo(it) }

        val plain: RequestBody
        if (raw.size < MIN_GZIP_BYTES) {
            // 太小的 body 压完可能更大，还多一个 header。原样发。
            plain = BufferRequestBody(body.contentType(), raw)
            return chain.proceed(request.newBuilder().method(request.method, plain).build())
        }

        val gzipped = Buffer()
        // GzipSink.close() 才会写出 gzip trailer，用 use 保证它一定被关闭。
        GzipSink(gzipped).buffer().use { it.writeAll(raw) }

        val compressed = object : RequestBody() {
            override fun contentType(): MediaType? = body.contentType()

            // 压缩结果已经整个在内存里，长度是确定的 —— 报真实长度而不用
            // chunked：Cloudflare / nginx 对 chunked 请求体的处理各有差异，
            // 而这里没有任何必要去踩那个坑。
            override fun contentLength(): Long = gzipped.size

            override fun writeTo(sink: BufferedSink) {
                // writeAll 会消费 buffer，而 OkHttp 在重试/重定向时会再次
                // 调用 writeTo——写成 copy 才不会第二次发出空 body。
                sink.writeAll(gzipped.copy())
            }
        }

        return chain.proceed(
            request.newBuilder()
                .header("Content-Encoding", "gzip")
                .method(request.method, compressed)
                .build(),
        )
    }

    /** 从已经序列化好的 buffer 重放 body，长度已知，避免退化成 chunked。 */
    private class BufferRequestBody(
        private val type: MediaType?,
        private val data: Buffer,
    ) : RequestBody() {
        override fun contentType(): MediaType? = type
        override fun contentLength(): Long = data.size

        override fun writeTo(sink: BufferedSink) {
            // write 会消费 source，因此每次写都从新的快照复制。
            sink.writeAll(data.copy())
        }
    }

    companion object {
        private const val MATCH_PATH = "/api/files/match"

        /** 小于这个体积压缩收益抵不过 header 开销。 */
        private const val MIN_GZIP_BYTES = 1024L
    }
}
