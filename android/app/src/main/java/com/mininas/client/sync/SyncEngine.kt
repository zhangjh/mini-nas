package com.mininas.client.sync

import android.content.ContentUris
import android.content.ContentResolver
import android.net.Uri
import android.provider.MediaStore
import androidx.documentfile.provider.DocumentFile
import com.mininas.client.MiniNasApp
import com.mininas.client.data.prefs.PendingUpload
import com.mininas.client.data.prefs.SyncHistoryEntry
import com.mininas.client.data.prefs.SyncStore
import com.mininas.client.data.prefs.SyncTaskDef
import com.mininas.client.data.prefs.SyncedFileEntry
import com.mininas.client.data.repo.toErrorMessage
import com.mininas.client.util.PathUtil
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.TimeoutCancellationException
import kotlinx.coroutines.async
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import retrofit2.HttpException
import java.io.FileNotFoundException
import java.util.UUID

/**
 * Syncs files from the device to the configured server path, mirroring the
 * directory structure. Reports progress via [progressBus] and persists
 * per-file results to [SyncStore].
 *
 * Two collection strategies, chosen per task by [SyncTaskDef.mediaRoot]:
 *
 * - **MediaStore** (media folders like DCIM/Pictures): queries the system
 *   MediaStore with `date_modified > lastSyncAt`, sorted descending. This
 *   is an indexed database lookup — no directory traversal needed, so
 *   only new/modified files are returned in O(log n).
 *
 * - **SAF** (arbitrary folders): walks the DocumentFile tree. Each
 *   directory's files are sorted by lastModified descending and
 *   collection stops at the watermark, so old files are skipped early.
 *
 * Both paths share the same watermark ([SyncStore.getLastSyncAt]) and
 * upload logic. The watermark records how far the *scan* has progressed and
 * is advanced whenever the scan completed, independent of upload outcomes;
 * files that failed are carried in a retry queue ([SyncStore.getPending])
 * and attempted again on the next run. Tying the watermark to a completely
 * clean run meant one bad file turned every later run into a full re-scan.
 *
 * Upload path is intentionally minimal — no per-file `mkdir`. The watermark
 * + local manifest already guarantee we only ship files that are new or
 * modified since the last successful sync, so every upload is useful work.
 * The server's `WriteFile` creates intermediate directories itself (MkdirAll).
 *
 * Before the upload phase, the collected list is pre-filtered: files that
 * are unchanged per the local manifest, or (on the first run) whose name
 * matches a file in the server-side tree, are removed entirely. They never
 * enter the upload loop, the total count, or per-file progress. On the
 * first run (watermark == 0, manifest empty), a single bulk
 * `GET /api/files/tree` request provides the remote names. Matching by file
 * name (not full relative path) means a reinstall or cache wipe — which
 * loses the local watermark and manifest — does not trigger a full
 * re-upload, even if the picked source folder or layout changed.
 */
class SyncEngine(
    private val app: MiniNasApp,
) {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)
    private val running: MutableMap<String, Job> = mutableMapOf()

    private val _isRunning: MutableStateFlow<Boolean> = MutableStateFlow(false)
    val isRunning: StateFlow<Boolean> = _isRunning.asStateFlow()

    private data class DocEntry(
        val relativeParent: String,
        val relativePath: String,
        val uri: Uri,
        val size: Long,
        val lastModified: Long,
        val mimeType: String,
    )

    fun start(task: SyncTaskDef): String {
        if (running[task.id]?.isActive == true) return task.id
        // Refuse to run without credentials. A sync started while logged out
        // can only produce 401s, and each one used to be interpreted as an
        // expired session — which is what reset the UI to the login screen
        // right after a successful login.
        if (app.settings.tokenSync().isNullOrBlank()) {
            app.syncProgress.update(task.id) {
                it.copy(phase = TaskProgress.Phase.FAILED, message = "未登录，已跳过同步")
            }
            return task.id
        }
        val runId = UUID.randomUUID().toString()
        // Mark SCANNING synchronously so SyncService sees an active task
        // immediately when it starts collecting progress. Without this, the
        // service may observe an empty task map and stop itself before the
        // coroutine has a chance to update progress.
        app.syncProgress.update(task.id) {
            it.copy(phase = TaskProgress.Phase.SCANNING, message = "准备同步…")
        }
        val job = scope.launch {
            _isRunning.value = true
            try {
                runSync(task, runId)
            } finally {
                _isRunning.value = false
                running.remove(task.id)
            }
        }
        running[task.id] = job
        return runId
    }

    /**
     * Starts [task] (or joins the in-flight run if already active) and
     * suspends until it completes. Intended for background callers such as
     * [AutoSyncWorker] that need to await the result.
     */
    suspend fun runOnce(task: SyncTaskDef) {
        start(task)
        // start() returns the existing runId if already active; join the
        // current job. If it already finished and removed itself, join is
        // a no-op.
        running[task.id]?.join()
    }

    fun cancel(taskId: String) {
        running[taskId]?.cancel()
        running.remove(taskId)
        app.syncProgress.update(taskId) { it.copy(phase = TaskProgress.Phase.CANCELLED) }
    }

    /**
     * Cancels every in-flight run. Called on logout and on session expiry so
     * no upload survives into an unauthenticated state.
     */
    fun cancelAll() {
        running.keys.toList().forEach { cancel(it) }
    }

    private suspend fun runSync(task: SyncTaskDef, runId: String) {
        // Enforce the "WiFi only" setting at run time, not just when the
        // periodic worker is scheduled: a run that started on Wi-Fi used to
        // keep uploading after the Wi-Fi link dropped, silently falling back
        // to the user's mobile data.
        val wifiOnly = runCatching { app.settings.wifiOnly.first() }.getOrDefault(true)
        val network = SyncNetworkMonitor(app, wifiOnly)
        network.start()
        try {
            runSyncInternal(task, runId, network)
        } finally {
            network.stop()
        }
    }

    private suspend fun runSyncInternal(
        task: SyncTaskDef,
        runId: String,
        network: SyncNetworkMonitor,
    ) {
        val bus = app.syncProgress
        val lastSyncAt = app.syncStore.getLastSyncAt(task.syncKey)

        // Do not even probe the server while the required network is gone.
        awaitNetwork(task.id, network)

        // Ensure the effective URL is fresh before any network call. This
        // covers manually-triggered syncs (which don't go through
        // AutoSyncWorker's refresh). current() only re-probes if the cache is
        // stale (>30s) or the LAN URL changed, so it's cheap on hot paths.
        runCatching { app.urlSelector.current() }

        bus.update(task.id) {
            it.copy(
                phase = TaskProgress.Phase.SCANNING,
                message = if (lastSyncAt > 0) "增量扫描文件…" else "扫描文件…",
            )
        }

        var files = mutableListOf<DocEntry>()
        val maxLastModified: Long
        try {
            maxLastModified = if (task.mediaRoot != null) {
                collectFromMediaStore(task.mediaRoot, files, task.id, lastSyncAt)
            } else {
                val root = DocumentFile.fromTreeUri(app, Uri.parse(task.sourceUri))
                if (root == null || !root.exists()) {
                    bus.update(task.id) { it.copy(phase = TaskProgress.Phase.FAILED, message = "无法访问源目录") }
                    return
                }
                collect(root, "", files, task.id, lastSyncAt)
            }
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            // A walk that throws used to escape runSync entirely, leaving the
            // task stuck in SCANNING forever (and the foreground service
            // alive with a dead notification).
            bus.update(task.id) {
                it.copy(phase = TaskProgress.Phase.FAILED, message = "扫描失败：${e.toErrorMessage()}")
            }
            return
        }

        // Retry queue carried over from earlier runs. These files are at or
        // below the watermark, so the collectors above never return them
        // again — without this queue a single failed upload would silently
        // drop the file until the task was recreated.
        val retryQueue = LinkedHashMap<String, PendingUpload>()
        app.syncStore.getPending(task.syncKey).forEach { retryQueue[it.relativePath] = it }
        if (retryQueue.isNotEmpty()) {
            val collected = files.mapTo(HashSet(files.size)) { it.relativePath }
            retryQueue.values.forEach { pending ->
                if (pending.relativePath !in collected) {
                    files.add(
                        DocEntry(
                            relativeParent = pending.relativeParent,
                            relativePath = pending.relativePath,
                            uri = Uri.parse(pending.uri),
                            size = pending.size,
                            lastModified = pending.lastModified,
                            mimeType = pending.mimeType,
                        ),
                    )
                }
            }
        }

        // Load the manifest and the remote file names BEFORE the upload
        // phase, so files that already exist are excluded from the task
        // entirely — they never enter the upload loop, the total count, or
        // the per-file progress.
        val manifest = app.syncStore.getSyncedFiles(task.syncKey).toMutableMap()

        // On the first run (no watermark), the local manifest is empty.
        // Fetch the server-side file tree so we can exclude files that
        // already exist in the target directory — this avoids redundant
        // re-uploads after a reinstall or cache wipe, when the local
        // watermark and manifest are gone. Matching is by file name only:
        // the server-side directory structure or the picked source folder
        // may differ from the previous run, so a path-exact comparison
        // would miss files that are in fact already synced. One bulk
        // request instead of N per-file probes.
        // A fresh run performs one remote request here, so make sure the
        // network is still usable before firing it.
        awaitNetwork(task.id, network)

        val remoteFileNames: Set<String> = if (lastSyncAt == 0L) {
            bus.update(task.id) { it.copy(message = "检查远端已同步文件…") }
            try {
                app.fileRepo.listFileTree(task.targetPath)
                    .asSequence()
                    .filter { !it.isDir }
                    .map { it.name }
                    .toSet()
            } catch (e: Exception) {
                emptySet()
            }
        } else {
            emptySet()
        }

        val history = mutableListOf<SyncHistoryEntry>()
        var preSkipped = 0

        // Pre-filter the collected list: drop every entry that is already
        // synced (unchanged per the local manifest, or present on the server
        // by name on the first run). The upload loop below therefore only
        // ever sees genuinely new/modified files.
        files = files.filterNot { entry ->
            val local = manifest[entry.relativePath]
            val localUpToDate = local != null &&
                local.size == entry.size &&
                (entry.lastModified == 0L || local.lastModified == entry.lastModified)
            val fileName = entry.relativePath.substringAfterLast('/')
            val onRemote = fileName in remoteFileNames
            if (!localUpToDate && !onRemote) return@filterNot false

            preSkipped++
            retryQueue.remove(entry.relativePath)
            if (onRemote && !localUpToDate) {
                manifest[entry.relativePath] = SyncedFileEntry(
                    relativePath = entry.relativePath,
                    size = entry.size,
                    lastModified = entry.lastModified,
                    syncedAt = System.currentTimeMillis(),
                )
            }
            history.add(
                SyncHistoryEntry(
                    id = UUID.randomUUID().toString(),
                    taskId = task.id,
                    relativePath = entry.relativePath,
                    status = "skipped",
                    size = entry.size,
                    message = if (onRemote) "远端已存在同名文件" else "本地已同步，未修改",
                )
            )
            true
        }.toMutableList()

        if (files.isEmpty()) {
            // Everything collected is already synced. Persist the manifest
            // (remote hits were just recorded) and advance the watermark so
            // the next run stays a no-op.
            withContext(NonCancellable) {
                app.syncStore.saveSyncedFiles(task.syncKey, manifest.values.toList())
                app.syncStore.appendHistory(history)
                app.syncStore.savePending(task.syncKey, retryQueue.values.toList())
                if (maxLastModified > 0) {
                    app.syncStore.saveLastSyncAt(task.syncKey, maxLastModified)
                }
            }
            bus.update(task.id) {
                it.copy(
                    phase = TaskProgress.Phase.DONE,
                    total = 0,
                    current = 0,
                    skipped = preSkipped,
                    message = when {
                        preSkipped > 0 -> "无新文件需要同步（已排除 $preSkipped 个已存在文件）"
                        lastSyncAt > 0 -> "无新文件需要同步"
                        else -> "目录为空"
                    },
                )
            }
            return
        }

        bus.update(task.id) {
            it.copy(
                phase = TaskProgress.Phase.UPLOADING,
                total = files.size,
                current = 0,
                succeeded = 0,
                failed = 0,
                skipped = preSkipped,
                message = if (retryQueue.isEmpty()) "开始上传" else "开始上传（含 ${retryQueue.size} 个待重试）",
            )
        }
        var succeeded = 0
        var failed = 0
        // Set when the session is gone. Once set, every remaining file is left
        // untouched: continuing would fire one 401 per file, and the rest of
        // the run could not succeed anyway.
        var abortedReason: String? = null

        try {
            var index = 0
            while (index < files.size) {
                if (abortedReason != null) break
                val entry = files[index]
                val cur = bus.get(task.id)
                if (cur?.phase == TaskProgress.Phase.CANCELLED) {
                    abortedReason = CANCELLED_MESSAGE
                    break
                }
                if (app.settings.tokenSync().isNullOrBlank()) {
                    abortedReason = AUTH_EXPIRED_MESSAGE
                    break
                }

                // Pause before starting the next file. While the required
                // network is gone this suspends without opening a socket, so
                // no bytes are sent over cellular.
                awaitNetwork(task.id, network)

                bus.update(task.id) {
                    it.copy(
                        current = index + 1,
                        currentFile = entry.relativePath,
                        fileProgress = 0f,
                        message = "上传 ${entry.relativePath}",
                    )
                }

                val fileName = entry.relativePath.substringAfterLast('/')
                val targetDir = PathUtil.join(task.targetPath, entry.relativeParent)

                val outcome = uploadWithNetworkGuard(
                    taskId = task.id,
                    entry = entry,
                    targetDir = targetDir,
                    fileName = fileName,
                    network = network,
                )

                if (outcome is UploadOutcome.NetworkLost) {
                    // The link dropped mid-upload and the request was
                    // cancelled. Don't count a failure and don't advance: the
                    // next iteration waits for the network, then this same
                    // file is retried from the start.
                    bus.update(task.id) {
                        it.copy(
                            phase = TaskProgress.Phase.PAUSED,
                            fileProgress = 0f,
                            message = network.pausedMessage(),
                        )
                    }
                    continue
                }

                when (outcome) {
                    is UploadOutcome.Success -> {
                        succeeded++
                        retryQueue.remove(entry.relativePath)
                        manifest[entry.relativePath] = SyncedFileEntry(
                            relativePath = entry.relativePath,
                            size = entry.size,
                            lastModified = entry.lastModified,
                            syncedAt = System.currentTimeMillis(),
                        )
                        history.add(
                            SyncHistoryEntry(
                                id = UUID.randomUUID().toString(),
                                taskId = task.id,
                                relativePath = entry.relativePath,
                                status = "success",
                                size = entry.size,
                            )
                        )
                    }
                    // Per-file timeout is not a cancellation of the whole
                    // run — keep going with the remaining files.
                    is UploadOutcome.Timeout -> {
                        failed++
                        enqueueRetry(retryQueue, entry, "上传超时")
                        history.add(
                            SyncHistoryEntry(
                                id = UUID.randomUUID().toString(),
                                taskId = task.id,
                                relativePath = entry.relativePath,
                                status = "failed",
                                message = "上传超时",
                                size = entry.size,
                            )
                        )
                    }
                    is UploadOutcome.Failure -> {
                        val err = outcome.error
                        failed++
                        // Source vanished (deleted or moved on the device):
                        // keeping it in the retry queue would report the
                        // same failure on every run forever.
                        val gone = err is FileNotFoundException
                        val message = when {
                            gone -> "源文件已不存在，已放弃"
                            else -> err?.toErrorMessage() ?: "上传失败"
                        }
                        if (err.isUnauthorized()) abortedReason = AUTH_EXPIRED_MESSAGE
                        if (gone) {
                            retryQueue.remove(entry.relativePath)
                        } else {
                            enqueueRetry(retryQueue, entry, message)
                        }
                        history.add(
                            SyncHistoryEntry(
                                id = UUID.randomUUID().toString(),
                                taskId = task.id,
                                relativePath = entry.relativePath,
                                status = "failed",
                                message = message,
                                size = entry.size,
                            )
                        )
                    }
                    is UploadOutcome.NetworkLost -> Unit
                }
                bus.update(task.id) { it.copy(succeeded = succeeded, failed = failed) }
                index++
            }
        } catch (e: CancellationException) {
            abortedReason = CANCELLED_MESSAGE
            throw e
        } catch (e: Exception) {
            failed++
            history.add(
                SyncHistoryEntry(
                    id = UUID.randomUUID().toString(),
                    taskId = task.id,
                    relativePath = "同步中断",
                    status = "failed",
                    message = e.toErrorMessage(),
                    size = 0,
                )
            )
        } finally {
            // Persisting progress must survive cancellation: a logout or a
            // session expiry cancels the job, but the successful uploads so
            // far still need to be recorded, otherwise they are re-uploaded.
            withContext(NonCancellable) {
                app.syncStore.saveSyncedFiles(task.syncKey, manifest.values.toList())
                app.syncStore.appendHistory(history)
                app.syncStore.savePending(task.syncKey, retryQueue.values.toList())

                // Advance the watermark whenever the scan itself completed —
                // failures no longer block it, because everything that failed
                // is now in the retry queue and gets another attempt on the
                // next run. Tying this to "the whole run had zero failures"
                // is what made one bad file turn every later run into a full
                // re-scan of the entire library.
                //
                // Skipped when the run was aborted (session gone / cancelled):
                // the untried files are neither in the manifest nor the retry
                // queue, so the watermark has to stay put for them to be
                // collected again.
                val overflowed = retryQueue.size > SyncStore.MAX_PENDING
                if (abortedReason == null && !overflowed && maxLastModified > 0) {
                    app.syncStore.saveLastSyncAt(task.syncKey, maxLastModified)
                }
            }

            val finalPhase = when {
                abortedReason == CANCELLED_MESSAGE -> TaskProgress.Phase.CANCELLED
                failed == 0 -> TaskProgress.Phase.DONE
                succeeded == 0 -> TaskProgress.Phase.FAILED
                else -> TaskProgress.Phase.DONE
            }
            bus.update(task.id) {
                // Only a clean finish fills the bar. A cancelled or aborted run
                // reports the real position instead of pretending it reached
                // 100%, which the UI would otherwise show next to “已取消”.
                val finishedAll = finalPhase == TaskProgress.Phase.DONE
                it.copy(
                    phase = finalPhase,
                    current = if (finishedAll) files.size else it.current,
                    fileProgress = if (finishedAll) 1f else it.fileProgress,
                    message = abortedReason?.let { r -> "$r（成功 $succeeded，失败 $failed）" }
                        ?: buildString {
                            append("完成：成功 $succeeded，已存在跳过 $preSkipped，失败 $failed")
                            if (retryQueue.isNotEmpty()) append("，待重试 ${retryQueue.size}")
                        },
                )
            }
        }
    }

    private sealed interface UploadOutcome {
        data object Success : UploadOutcome
        data object NetworkLost : UploadOutcome
        data class Timeout(val error: Throwable?) : UploadOutcome
        data class Failure(val error: Throwable?) : UploadOutcome
    }

    /**
     * Suspends the run while [network] is unavailable. The task is put into
     * PAUSED so the UI/notification can explain why it is waiting; the
     * previous phase is restored once a usable network returns.
     */
    private suspend fun awaitNetwork(taskId: String, network: SyncNetworkMonitor) {
        if (network.isNetworkAvailable()) return
        val previousPhase = app.syncProgress.get(taskId)?.phase
        app.syncProgress.update(taskId) {
            it.copy(phase = TaskProgress.Phase.PAUSED, message = network.pausedMessage())
        }
        network.awaitAvailable()
        app.syncProgress.update(taskId) {
            if (it.phase != TaskProgress.Phase.PAUSED) {
                it
            } else {
                it.copy(
                    phase = if (previousPhase == TaskProgress.Phase.SCANNING) {
                        TaskProgress.Phase.SCANNING
                    } else {
                        TaskProgress.Phase.UPLOADING
                    },
                    message = "网络已恢复，继续同步…",
                )
            }
        }
    }

    /**
     * Runs one upload while watching [network]. If the required network
     * disappears mid-request the OkHttp call is cancelled, so a Wi-Fi drop
     * cannot keep streaming the rest of a large file over cellular.
     */
    private suspend fun uploadWithNetworkGuard(
        taskId: String,
        entry: DocEntry,
        targetDir: String,
        fileName: String,
        network: SyncNetworkMonitor,
    ): UploadOutcome {
        var networkLost = false
        return coroutineScope {
            val upload = async {
                try {
                    withTimeout(SINGLE_UPLOAD_TIMEOUT_MS) {
                        app.fileRepo.uploadFile(
                            path = targetDir,
                            contentResolver = app.contentResolver,
                            uri = entry.uri,
                            fileName = fileName,
                            size = entry.size,
                            mimeType = entry.mimeType,
                            onProgress = { p ->
                                app.syncProgress.update(taskId) { it.copy(fileProgress = p) }
                            },
                        )
                    }
                    UploadOutcome.Success
                } catch (e: TimeoutCancellationException) {
                    UploadOutcome.Timeout(e)
                } catch (e: CancellationException) {
                    throw e
                } catch (e: Exception) {
                    UploadOutcome.Failure(e)
                }
            }
            val guard = launch {
                network.available.first { !it }
                networkLost = true
                upload.cancel()
            }
            try {
                upload.await()
            } catch (e: CancellationException) {
                if (networkLost) UploadOutcome.NetworkLost else throw e
            } finally {
                guard.cancel()
            }
        }
    }

    /** Records [entry] in the retry queue with an incremented attempt count. */
    private fun enqueueRetry(
        queue: MutableMap<String, PendingUpload>,
        entry: DocEntry,
        error: String,
    ) {
        queue[entry.relativePath] = PendingUpload(
            relativeParent = entry.relativeParent,
            relativePath = entry.relativePath,
            uri = entry.uri.toString(),
            size = entry.size,
            lastModified = entry.lastModified,
            mimeType = entry.mimeType,
            attempts = (queue[entry.relativePath]?.attempts ?: 0) + 1,
            lastError = error,
        )
    }

    /**
     * True when the throwable is an HTTP 401, i.e. the request reached the
     * server but was rejected for missing/expired credentials.
     */
    private fun Throwable?.isUnauthorized(): Boolean =
        this is HttpException && code() == 401

    /**
     * Queries MediaStore for new/modified media files under [mediaRoot].
     * Returns the maximum date_modified (in ms) seen across ALL matched
     * files, so the caller can advance the watermark.
     *
     * Incremental filter: when [lastSyncAt] > 0, only files with
     * `date_modified > lastSyncAt/1000` are returned (MediaStore stores
     * seconds, the watermark is in ms). When [lastSyncAt] is 0 (first
     * run), all files under [mediaRoot] are returned.
     *
     * This is a single indexed database query per collection (Images,
     * Video) — no directory traversal, so it's dramatically faster than
     * walking the SAF tree for large photo libraries.
     */
    private fun collectFromMediaStore(
        mediaRoot: String,
        out: MutableList<DocEntry>,
        taskId: String,
        lastSyncAt: Long,
    ): Long {
        val resolver: ContentResolver = app.contentResolver
        var maxLastModified = 0L

        // MediaStore stores date_modified in seconds; our watermark is in ms.
        val lastSyncSeconds = lastSyncAt / 1000

        val projection = arrayOf(
            MediaStore.MediaColumns._ID,
            MediaStore.MediaColumns.DISPLAY_NAME,
            MediaStore.MediaColumns.SIZE,
            MediaStore.MediaColumns.DATE_MODIFIED,
            MediaStore.MediaColumns.MIME_TYPE,
            MediaStore.MediaColumns.RELATIVE_PATH,
        )

        // Scope to mediaRoot and its subfolders. RELATIVE_PATH looks like
        // "DCIM/Camera/" (trailing slash, no leading slash).
        val selection = buildString {
            if (lastSyncAt > 0) append("${MediaStore.MediaColumns.DATE_MODIFIED} > ?")
            else append("${MediaStore.MediaColumns.DATE_MODIFIED} >= 0")
            append(" AND ${MediaStore.MediaColumns.RELATIVE_PATH} LIKE ?")
        }
        val selectionArgs = if (lastSyncAt > 0) {
            arrayOf(lastSyncSeconds.toString(), "$mediaRoot/%")
        } else {
            arrayOf("$mediaRoot/%")
        }
        val sortOrder = "${MediaStore.MediaColumns.DATE_MODIFIED} DESC"

        // Query Images and Video collections. Audio is omitted since the
        // primary use case is photo/video backup; add it here if needed.
        val collections = listOf(
            MediaStore.Images.Media.EXTERNAL_CONTENT_URI,
            MediaStore.Video.Media.EXTERNAL_CONTENT_URI,
        )

        for (collection in collections) {
            resolver.query(collection, projection, selection, selectionArgs, sortOrder)?.use { cursor ->
                val idCol = cursor.getColumnIndexOrThrow(MediaStore.MediaColumns._ID)
                val nameCol = cursor.getColumnIndexOrThrow(MediaStore.MediaColumns.DISPLAY_NAME)
                val sizeCol = cursor.getColumnIndexOrThrow(MediaStore.MediaColumns.SIZE)
                val dateCol = cursor.getColumnIndexOrThrow(MediaStore.MediaColumns.DATE_MODIFIED)
                val mimeCol = cursor.getColumnIndexOrThrow(MediaStore.MediaColumns.MIME_TYPE)
                val relPathCol = cursor.getColumnIndexOrThrow(MediaStore.MediaColumns.RELATIVE_PATH)

                while (cursor.moveToNext()) {
                    val id = cursor.getLong(idCol)
                    val name = cursor.getString(nameCol) ?: continue
                    val size = cursor.getLong(sizeCol)
                    val dateModifiedSecs = cursor.getLong(dateCol)
                    val dateModifiedMs = dateModifiedSecs * 1000L
                    val mimeType = cursor.getString(mimeCol) ?: "application/octet-stream"
                    val relPath = cursor.getString(relPathCol) ?: ""

                    if (dateModifiedMs > maxLastModified) maxLastModified = dateModifiedMs

                    val contentUri = ContentUris.withAppendedId(collection, id)

                    // Build path relative to mediaRoot so the server-side
                    // structure mirrors the picked folder.
                    // relPath = "DCIM/Camera/Sub/" → strip "DCIM/" prefix
                    val relativeParent = relPath
                        .removePrefix("$mediaRoot/")
                        .trimEnd('/')

                    out.add(
                        DocEntry(
                            relativeParent = relativeParent,
                            relativePath = if (relativeParent.isEmpty()) name else "$relativeParent/$name",
                            uri = contentUri,
                            size = size,
                            lastModified = dateModifiedMs,
                            mimeType = mimeType,
                        ),
                    )
                    app.syncProgress.update(taskId) {
                        it.copy(message = "扫描文件… 已发现 ${out.size} 个")
                    }
                }
            }
        }
        return maxLastModified
    }

    /**
     * Recursively walks [node] and appends files that need processing to
     * [out]. Returns the maximum lastModified seen across ALL files
     * (including skipped ones), so the caller can advance the watermark.
     *
     * Incremental filter: within each directory, files are sorted by
     * lastModified descending. We collect files while their lastModified
     * is strictly greater than [lastSyncAt], and stop as soon as we
     * encounter one at or below the watermark — because the list is
     * sorted, every remaining file is equally old. Subdirectories are
     * always recursed into (a subdir may contain new files even when
     * the parent directory's own files are all old).
     *
     * When [lastSyncAt] is 0 (first run), no filtering is applied and
     * every file is collected.
     */
    private fun collect(
        node: DocumentFile,
        parent: String,
        out: MutableList<DocEntry>,
        taskId: String,
        lastSyncAt: Long,
    ): Long {
        var maxLastModified = 0L
        // lastModified() is a per-file call into the DocumentsProvider, so it
        // is resolved once here instead of inside the sort comparator and
        // again in the loop below — on a 5k-file directory that halves the
        // IPC count of a scan.
        val files = mutableListOf<Pair<DocumentFile, Long>>()
        node.listFiles().forEach { child ->
            val name = child.name ?: return@forEach
            if (child.isDirectory) {
                maxLastModified = maxOf(
                    maxLastModified,
                    collect(child, if (parent.isEmpty()) name else "$parent/$name", out, taskId, lastSyncAt),
                )
            } else if (child.isFile) {
                files.add(child to child.lastModified())
            }
        }

        // Sort newest-first so we can stop at the watermark.
        files.sortByDescending { it.second }

        for ((file, lm) in files) {
            if (lm > maxLastModified) maxLastModified = lm

            // Once we hit a file at or below the watermark, all remaining
            // files (sorted descending) are equally old — stop.
            if (lastSyncAt > 0 && lm <= lastSyncAt) break

            val name = file.name ?: continue
            out.add(
                DocEntry(
                    relativeParent = parent,
                    relativePath = if (parent.isEmpty()) name else "$parent/$name",
                    uri = file.uri,
                    size = file.length(),
                    lastModified = lm,
                    mimeType = file.type ?: "application/octet-stream",
                ),
            )
            app.syncProgress.update(taskId) {
                it.copy(message = "扫描文件… 已发现 ${out.size} 个")
            }
        }
        return maxLastModified
    }

    companion object {
        /**
         * 单个文件上传超时。当 App 切换至后台时系统可能冻结 socket，
         * 此超时确保不会无限期卡住整个同步流程。
         */
        private const val SINGLE_UPLOAD_TIMEOUT_MS = 300_000L // 5 分钟

        private const val AUTH_EXPIRED_MESSAGE = "登录已失效，同步中止"
        private const val CANCELLED_MESSAGE = "同步已取消"
    }
}
