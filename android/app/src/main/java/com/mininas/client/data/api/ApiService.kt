package com.mininas.client.data.api

import okhttp3.MultipartBody
import okhttp3.RequestBody
import okhttp3.ResponseBody
import retrofit2.http.Body
import retrofit2.http.DELETE
import retrofit2.http.GET
import retrofit2.http.Multipart
import retrofit2.http.POST
import retrofit2.http.PUT
import retrofit2.http.Part
import retrofit2.http.Path
import retrofit2.http.Query

/**
 * Retrofit interface mirroring the server's `/api` routes defined in
 * `server/internal/api/router.go`.
 *
 * Endpoints that require JWT are protected server-side via middleware; the
 * `Authorization` header is added by [AuthInterceptor].
 */
interface ApiService {

    // ---- health & auth (public) ----

    @GET("/api/health")
    suspend fun health(): ApiResponse<Map<String, String>>

    @GET("/api/auth/status")
    suspend fun authStatus(): ApiResponse<AuthStatus>

    @POST("/api/auth/login")
    suspend fun login(@Body body: LoginRequest): ApiResponse<LoginResponse>

    @POST("/api/auth/register")
    suspend fun register(@Body body: LoginRequest): ApiResponse<LoginResponse>

    // ---- files ----

    @GET("/api/files")
    suspend fun listFiles(
        @Query("path") path: String? = null,
        @Query("page") page: Int? = null,
        @Query("page_size") pageSize: Int? = null,
        @Query("sort_by") sortBy: String? = null,
        @Query("sort_desc") sortDesc: Boolean? = null,
    ): ApiResponse<FileList>

    @GET("/api/files/search")
    suspend fun searchFiles(
        @Query("q") q: String,
        @Query("path") path: String? = null,
    ): ApiResponse<List<FileInfo>>

    /**
     * 把待上传文件的「文件名 + 大小」发给服务端，只收回命中的那些。
     *
     * 比拉整棵树省得多：树的大小与远端文件数同阶，而这里进出的数据量只与
     * 本次待传数量相关，且请求体走客户端上行，不占用 NAS 那条窄上行。
     */
    @POST("/api/files/match")
    suspend fun matchFiles(@Body body: MatchRequest): ApiResponse<MatchResult>

    // ---- 分片 / 断点续传上传（Android 同步） ----

    @PUT("/api/upload/init")
    suspend fun uploadInit(@Body body: UploadInitRequest): ApiResponse<UploadInitResult>

    /** 写入单个分片。分片序号是路径参数，服务端按它算写入偏移。 */
    @PUT("/api/upload/{id}/part/{index}")
    suspend fun uploadPart(
        @Path("id") id: String,
        @Path("index") index: Int,
        @Body body: RequestBody,
    ): ApiResponse<Unit>

    @PUT("/api/upload/{id}/complete")
    suspend fun uploadComplete(@Path("id") id: String): ApiResponse<UploadCompleteResult>

    @Multipart
    @POST("/api/files/upload")
    suspend fun uploadFile(
        @Query("path") path: String,
        @Part part: MultipartBody.Part,
    ): ApiResponse<UploadResult>

    @GET("/api/files/download")
    suspend fun downloadFile(@Query("path") path: String): ResponseBody

    @GET("/api/files/preview")
    suspend fun previewFile(@Query("path") path: String): ResponseBody

    @GET("/api/thumb")
    suspend fun thumbnail(@Query("path") path: String): ResponseBody

    // ---- file operations ----

    @POST("/api/mkdir")
    suspend fun mkdir(@Body body: MkdirRequest): ApiResponse<Unit>

    @DELETE("/api/file")
    suspend fun deleteFile(@Body body: DeleteRequest): ApiResponse<Unit>

    @PUT("/api/file/rename")
    suspend fun renameFile(@Body body: RenameRequest): ApiResponse<Unit>

    @POST("/api/file/move")
    suspend fun moveFiles(@Body body: MoveCopyRequest): ApiResponse<Unit>

    @POST("/api/file/copy")
    suspend fun copyFiles(@Body body: MoveCopyRequest): ApiResponse<Unit>

    // ---- system dirs (for mount picker) ----

    @GET("/api/system/dirs")
    suspend fun listSystemDirs(@Query("path") path: String? = null): ApiResponse<List<SystemDir>>

    // ---- mounts ----

    @GET("/api/mounts")
    suspend fun listMounts(): ApiResponse<List<Mount>>

    @POST("/api/mounts")
    suspend fun createMount(@Body body: CreateMountRequest): ApiResponse<Mount>

    @PUT("/api/mounts")
    suspend fun updateMount(
        @Query("name") name: String,
        @Body body: UpdateMountRequest,
    ): ApiResponse<Mount>

    @DELETE("/api/mounts")
    suspend fun deleteMount(@Query("name") name: String): ApiResponse<Unit>
}
