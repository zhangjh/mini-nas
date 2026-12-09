package com.mininas.client.data.api

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/**
 * Unified API envelope returned by the mini-nas server.
 * JSON keys are snake_case to match the Go server's `json` tags.
 */
@Serializable
data class ApiResponse<T>(
    val ok: Boolean = false,
    val data: T? = null,
    val error: String? = null,
)

@Serializable
data class FileInfo(
    val name: String,
    val path: String,
    val size: Long = 0,
    @SerialName("is_dir") val isDir: Boolean = false,
    @SerialName("mod_time") val modTime: Long = 0,
    val mode: Long = 0,
)

@Serializable
data class FileList(
    val items: List<FileInfo> = emptyList(),
    val total: Int = 0,
    val page: Int = 0,
    @SerialName("page_size") val pageSize: Int = 0,
    val path: String = "",
)

@Serializable
data class LoginRequest(
    val username: String,
    val password: String,
)

@Serializable
data class LoginResponse(
    val token: String,
    @SerialName("expires_at") val expiresAt: Long = 0,
    val username: String = "",
)

@Serializable
data class AuthStatus(
    @SerialName("has_users") val hasUsers: Boolean = false,
)

@Serializable
data class Mount(
    val id: String = "",
    val name: String,
    val path: String,
    @SerialName("created_at") val createdAt: Long = 0,
)

@Serializable
data class MkdirRequest(val path: String)

@Serializable
data class DeleteRequest(val path: String)

@Serializable
data class RenameRequest(
    val path: String,
    @SerialName("new_name") val newName: String,
)

@Serializable
data class MoveCopyRequest(
    val paths: List<String>,
    val dest: String,
)

@Serializable
data class CreateMountRequest(
    val name: String,
    val path: String,
)

@Serializable
data class UpdateMountRequest(val path: String)

@Serializable
data class UploadResult(
    val size: Long = 0,
    val path: String = "",
    val name: String = "",
)

@Serializable
data class SystemDir(
    val name: String,
    val path: String,
)

/**
 * 创建一个分片上传会话。带上 [uploadId] 表示续传：服务端会返回还有哪些
 * 分片没落盘，客户端只补传缺失部分。
 */
@Serializable
data class UploadInitRequest(
    val path: String,
    val name: String,
    @SerialName("upload_id") val uploadId: String = "",
    val md5: String = "",
    val size: Long,
    @SerialName("chunk_size") val chunkSize: Long,
)

/**
 * 会话状态。[chunkSize] 以服务端返回值为准——续传时会话里已经写进去的
 * 分片是按老尺寸排的，客户端改尺寸会让所有偏移错位。
 */
@Serializable
data class UploadInitResult(
    @SerialName("upload_id") val uploadId: String = "",
    @SerialName("chunk_size") val chunkSize: Long = 0,
    @SerialName("chunk_count") val chunkCount: Int = 0,
    val size: Long = 0,
    /** 已完整落盘的分片下标。 */
    val uploaded: List<Int> = emptyList(),
)

@Serializable
data class UploadCompleteResult(
    val size: Long = 0,
    val path: String = "",
    val name: String = "",
    val duplicate: Boolean = false,
)

/** 「文件名 + 大小」比对的一项：同步时用来判断远端是否已有这份内容。 */
@Serializable
data class MatchFile(val name: String, val size: Long)

@Serializable
data class MatchRequest(val path: String, val files: List<MatchFile>)

/**
 * [matched] 是命中项在 [MatchRequest.files] 里的下标。
 *
 * 只回下标而不是「文件名 + 大小」：响应走 NAS 上行（家宽最窄的一段），
 * 命中率高时（重装后整库比对）这样能省一个数量级。
 */
@Serializable
data class MatchResult(val matched: List<Int> = emptyList())
