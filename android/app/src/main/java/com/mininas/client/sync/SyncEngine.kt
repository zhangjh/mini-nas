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
import com.mininas.client.data.repo.ChunkedUploader
import com.mininas.client.data.repo.FileRepository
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
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import retrofit2.HttpException
import java.io.FileNotFoundException
import java.util.UUID
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.atomic.AtomicInteger
import java.util.concurrent.atomic.AtomicReference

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
 * The upload phase runs [UPLOAD_CONCURRENCY] files in parallel and every file
 * gets a size-aware timeout (see [uploadTimeoutMs]) — a fixed 60s response
 * timeout used to abort any multi-megabyte upload on a slow link. A circuit
 * breaker aborts the run when several files in a row time out with nothing
 * succeeding, instead of grinding through a whole camera roll that can only
 * fail.
 *
 * When the "LAN only" setting is on, every file waits for the LAN route
 * (`ServerUrlSelector.isLanActive`) before it starts; leaving the local
 * network pauses the run instead of silently falling back to the (much
 * slower, and metered) public address.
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
        // Enforce the network settings at run time, not just when the periodic
        // worker is scheduled: a run that started on Wi-Fi used to keep
        // uploading after the Wi-Fi link dropped, silently falling back
        // to the user's mobile data.
        val wifiOnly = runCatching { app.settings.wifiOnly.first() }.getOrDefault(true)
        // LAN-only mode: the NAS is reachable over the public route as well,
        // but that route is orders of magnitude slower, so the user can
        // restrict uploading to the local network.
        val lanOnly = runCatching { app.settings.lanOnly.first() }.getOrDefault(false)
        if (lanOnly && app.urlSelector.lanUrlSync().isBlank()) {
            app.syncProgress.update(task.id) {
                it.copy(
                    phase = TaskProgress.Phase.FAILED,
                    message = "已开启仅局域网同步，但未配置内网地址",
                )
            }
            return
        }
        val network = SyncNetworkMonitor(app, wifiOnly)
        network.start()
        try {
            runSyncInternal(task, runId, network, lanOnly)
        } finally {
            network.stop()
        }
    }

    private suspend fun runSyncInternal(
        task: SyncTaskDef,
        runId: String,
        network: SyncNetworkMonitor,
        lanOnly: Boolean,
    ) {
        val bus = app.syncProgress
        val lastSyncAt = app.syncStore.getLastSyncAt(task.syncKey)

        // Do not even probe the server while the required route is gone.
        awaitUsableRoute(task.id, network, lanOnly)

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

        // 远端核对：一次批量查询，把「远端已有」的文件从任务里剔除。
        //
        // 优先用 exists 按「确切路径 + 大小」比对。早先的实现是首轮拉整棵树
        // 再按文件名匹配，误跳过很常见：不同相机目录里的 IMG_0001.JPG、
        // 不同子目录里的同名文档，都会被当成已同步而不上传——这类文件用户
        // 永远看不到，属于静默丢数据。exists 一次请求覆盖 500 个路径，成本
        // 与树查询同量级，但结论是确定的。
        //
        // 服务端较旧没有该接口时（404）退回原来的树 + 文件名匹配，行为与
        // 之前一致。
        // 下面这次远端核对会发真实请求，先确认路由可用（仅局域网模式下
        // 不在家时不该把请求发到公网地址）。
        awaitUsableRoute(task.id, network, lanOnly)

        val remoteExact: Map<String, Long>? = if (files.isNotEmpty()) {
            bus.update(task.id) { it.copy(message = "核对远端已同步文件…") }
            val prefix = task.targetPath.trimEnd('/') + "/"
            runCatching {
                files
                    .chunked(FileRepository.EXISTS_BATCH)
                    .flatMap { group ->
                        app.fileRepo
                            .existsBatch(group.map { PathUtil.join(task.targetPath, it.relativePath) })
                            .map { (path, size) -> path.removePrefix(prefix) to size }
                    }
                    .toMap()
            }.getOrNull()
        } else {
            emptyMap()
        }

        // 退路：按文件名比对。只在 exists 不可用且是首轮（本地清单为空）时
        // 才拉整棵树——重装 App 或清缓存后清单全丢，这一遍能避免整库重传。
        val remoteFileNames: Set<String> = if (remoteExact == null && lastSyncAt == 0L) {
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
            // exists 给的是「路径 → 大小」，必须两者都对上才算已同步：同名
            // 同路径但内容变了（重拍、编辑后覆盖）仍然要重传。
            val onRemote = if (remoteExact != null) {
                remoteExact[entry.relativePath] == entry.size
            } else {
                fileName in remoteFileNames
            }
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
                    message = if (onRemote) "远端已存在相同文件" else "本地已同步，未修改",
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
        // Uploads run in parallel, [UPLOAD_CONCURRENCY] files at a time.
        //
        // A run used to be strictly sequential: one file per round-trip, so
        // every file paid the full per-request latency (over the public
        // tunnel that was ~1-2s of RTT plus a fresh handshake after each
        // timeout) before the next byte moved. Multiple streams keep the link
        // busy, which is exactly what a camera roll of small JPEGs needs.
        val workerCount = UPLOAD_CONCURRENCY.coerceIn(1, files.size)
        val nextIndex = AtomicInteger(0)
        // Set when the run must stop touching the remaining files: session
        // gone (each further file would only 401), user cancelled, or the
        // bandwidth circuit breaker tripped. Atomic — every worker reads it.
        val abortReason = AtomicReference<String?>(null)
        val processed = AtomicInteger(0)
        val succeededCount = AtomicInteger(0)
        val failedCount = AtomicInteger(0)
        // index -> current in-flight file (path + its own 0..1 fraction).
        // Summed for the aggregate bar so it keeps moving while a large file
        // uploads, and exposed as a list so the UI can show per-file
        // percentages even with several uploads in parallel.
        val inFlight = ConcurrentHashMap<Int, ActiveFileProgress>()
        // Guards the manifest, the retry queue, the history and the
        // consecutive-timeout streak.
        val stateLock = Mutex()
        // Serializes the "wait for a usable route" gate: without it all three
        // workers would poll (and re-probe the LAN address) independently
        // while paused.
        val routeGate = Mutex()
        var consecutiveTimeouts = 0

        fun publishProgress() {
            val active = inFlight.entries.sortedBy { it.key }.map { it.value }
            val partial = active.sumOf { it.fraction.toDouble() }.toFloat()
                .coerceAtMost(workerCount.toFloat())
            bus.update(task.id) {
                it.copy(
                    current = processed.get(),
                    fileProgress = partial,
                    activeFiles = active,
                    succeeded = succeededCount.get(),
                    failed = failedCount.get(),
                )
            }
        }

        try {
            coroutineScope {
                repeat(workerCount) {
                    launch {
                        var index = nextIndex.getAndIncrement()
                        while (index < files.size) {
                            if (abortReason.get() != null) return@launch
                            val entry = files[index]

                            if (bus.get(task.id)?.phase == TaskProgress.Phase.CANCELLED) {
                                abortReason.compareAndSet(null, CANCELLED_MESSAGE)
                                return@launch
                            }
                            if (app.settings.tokenSync().isNullOrBlank()) {
                                abortReason.compareAndSet(null, AUTH_EXPIRED_MESSAGE)
                                return@launch
                            }

                            // Pause before starting this file. While the
                            // required network — or, in LAN-only mode, the LAN
                            // route — is gone this suspends without opening a
                            // socket, so no bytes are sent over a metered or
                            // public link.
                            if (!routeUsable(network, lanOnly)) {
                                routeGate.withLock { awaitUsableRoute(task.id, network, lanOnly) }
                            }

                            bus.update(task.id) {
                                it.copy(
                                    currentFile = entry.relativePath,
                                    message = "上传 ${entry.relativePath}",
                                )
                            }

                            val fileName = entry.relativePath.substringAfterLast('/')
                            val targetDir = PathUtil.join(task.targetPath, entry.relativeParent)

                            val outcome = uploadWithNetworkGuard(
                                entry = entry,
                                targetDir = targetDir,
                                fileName = fileName,
                                network = network,
                                // 上一轮中断时留下的分片会话：带上它，服务端
                                // 只收缺失的分片，而不是把整个视频重传一遍。
                                resumeUploadId = retryQueue[entry.relativePath]?.uploadId,
                                onProgress = { p ->
                                    // The body reports every 64KB. Feed the bus
                                    // only on visible steps, otherwise the
                                    // notification would be reposted thousands
                                    // of times per file.
                                    val previous = inFlight[index]?.fraction ?: 0f
                                    if (p >= 1f || p - previous >= PROGRESS_EPSILON) {
                                        inFlight[index] = ActiveFileProgress(entry.relativePath, p)
                                        publishProgress()
                                    }
                                },
                            )

                            if (outcome is UploadOutcome.NetworkLost) {
                                // The link dropped mid-upload and the request
                                // was cancelled. Don't count a failure: retry
                                // this same file once the route is back.
                                inFlight.remove(index)
                                bus.update(task.id) {
                                    it.copy(
                                        phase = TaskProgress.Phase.PAUSED,
                                        message = network.pausedMessage(),
                                    )
                                }
                                continue
                            }

                            inFlight.remove(index)

                            stateLock.withLock {
                                when (outcome) {
                                    is UploadOutcome.Success -> {
                                        consecutiveTimeouts = 0
                                        succeededCount.incrementAndGet()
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
                                    // A per-file timeout is not a cancellation
                                    // of the whole run — keep going with the
                                    // remaining files, unless the link is
                                    // clearly unusable (see the breaker).
                                    is UploadOutcome.Timeout -> {
                                        failedCount.incrementAndGet()
                                        consecutiveTimeouts++
                                        enqueueRetry(retryQueue, entry, "上传超时", outcome.uploadId)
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
                                        // Circuit breaker: with nothing
                                        // succeeding and timeouts piling up,
                                        // grinding through the rest of a
                                        // 166-file batch only burns time and
                                        // battery — every file fails the same
                                        // way.
                                        if (consecutiveTimeouts >= TIMEOUT_BREAKER &&
                                            succeededCount.get() == 0
                                        ) {
                                            abortReason.compareAndSet(
                                                null,
                                                "连续 $consecutiveTimeouts 个文件上传超时，已中止本轮" +
                                                    "（带宽不足或服务端无响应）",
                                            )
                                        }
                                    }
                                    is UploadOutcome.Failure -> {
                                        val err = outcome.error
                                        failedCount.incrementAndGet()
                                        // Source vanished (deleted or moved on
                                        // the device): keeping it in the retry
                                        // queue would report the same failure
                                        // on every run forever.
                                        val gone = err is FileNotFoundException
                                        val message = when {
                                            gone -> "源文件已不存在，已放弃"
                                            else -> err?.toErrorMessage() ?: "上传失败"
                                        }
                                        if (err.isUnauthorized()) {
                                            abortReason.compareAndSet(null, AUTH_EXPIRED_MESSAGE)
                                        }
                                        if (gone) {
                                            retryQueue.remove(entry.relativePath)
                                        } else {
                                            enqueueRetry(retryQueue, entry, message, outcome.uploadId)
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
                                processed.incrementAndGet()
                            }
                            publishProgress()

                            index = nextIndex.getAndIncrement()
                        }
                    }
                }
            }
        } catch (e: CancellationException) {
            abortReason.compareAndSet(null, CANCELLED_MESSAGE)
            throw e
        } catch (e: Exception) {
            failedCount.incrementAndGet()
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
            val succeeded = succeededCount.get()
            val failed = failedCount.get()
            val aborted = abortReason.get()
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
                // Skipped when the run was aborted (session gone / cancelled /
                // breaker tripped): the untried files are neither in the
                // manifest nor the retry queue, so the watermark has to stay
                // put for them to be collected again.
                val overflowed = retryQueue.size > SyncStore.MAX_PENDING
                if (aborted == null && !overflowed && maxLastModified > 0) {
                    app.syncStore.saveLastSyncAt(task.syncKey, maxLastModified)
                }
            }

            val finalPhase = when {
                aborted == CANCELLED_MESSAGE -> TaskProgress.Phase.CANCELLED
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
                    current = if (finishedAll) files.size else processed.get(),
                    fileProgress = if (finishedAll) 0f else it.fileProgress,
                    // The run is over: no file is in flight anymore, so drop
                    // the per-file rows instead of leaving the last percentage
                    // frozen under "已完成"/"已取消".
                    activeFiles = emptyList(),
                    message = aborted?.let { r -> "$r（成功 $succeeded，失败 $failed）" }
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
        // uploadId 是分片会话 id：失败时带回去存进重试队列，下一轮从缺失的
        // 分片接着传，而不是从 0 重来。
        data class Timeout(val error: Throwable?, val uploadId: String? = null) : UploadOutcome
        data class Failure(val error: Throwable?, val uploadId: String? = null) : UploadOutcome
    }

    /**
     * Suspends the run until the route required for syncing is usable again.
     *
     * Two conditions, both polled while paused:
     * - the network the user allows ([SyncNetworkMonitor]);
     * - when [lanOnly] is set, the *LAN* route is the one in use. The public
     *   address is reachable everywhere but can be orders of magnitude slower
     *   than the local network, so a run started at home must not silently
     *   keep uploading over the internet after the device leaves it.
     *
     * The task is put into PAUSED so the UI/notification can explain why it is
     * waiting; the previous phase is restored once the route is usable.
     */
    private suspend fun awaitUsableRoute(
        taskId: String,
        network: SyncNetworkMonitor,
        lanOnly: Boolean,
    ) {
        if (routeUsable(network, lanOnly)) return
        val previousPhase = app.syncProgress.get(taskId)?.phase
        app.syncProgress.update(taskId) {
            it.copy(phase = TaskProgress.Phase.PAUSED, message = pausedMessage(network, lanOnly))
        }
        // Force a probe immediately, then every [PROBE_RETRY_MS]: the cached
        // LAN decision is only re-evaluated after 30s, but the user may just
        // have walked into the NAS network, and waiting half a minute at the
        // start of a manual run looks like a hang.
        var lastProbe = 0L
        while (!routeUsable(network, lanOnly)) {
            val now = System.currentTimeMillis()
            if (lanOnly && now - lastProbe >= PROBE_RETRY_MS) {
                lastProbe = now
                runCatching { app.urlSelector.refresh() }
                if (routeUsable(network, lanOnly)) break
            }
            delay(ROUTE_POLL_MS)
        }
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

    private fun routeUsable(network: SyncNetworkMonitor, lanOnly: Boolean): Boolean =
        network.isNetworkAvailable() && (!lanOnly || app.urlSelector.isLanActive())

    private fun pausedMessage(network: SyncNetworkMonitor, lanOnly: Boolean): String =
        if (lanOnly && network.isNetworkAvailable()) {
            "仅在局域网同步：当前不在 NAS 所在网络，等待中…"
        } else {
            network.pausedMessage()
        }

    /**
     * Runs one upload while watching [network]. If the required network
     * disappears mid-request the OkHttp call is cancelled, so a Wi-Fi drop
     * cannot keep streaming the rest of a large file over cellular.
     *
     * 大于 [ChunkedUploader.CHUNK_SIZE] 的文件走分片协议（8MB 一片、多路
     * 并行、失败可续传）：整包上传在高 RTT 链路上填不满带宽，且一个请求
     * 传到底意味着中途断开就得从 0 重来。小文件仍走单请求——它们的耗时
     * 几乎全在往返上，分片的 init/complete 反而更贵。
     */
    private suspend fun uploadWithNetworkGuard(
        entry: DocEntry,
        targetDir: String,
        fileName: String,
        network: SyncNetworkMonitor,
        resumeUploadId: String? = null,
        onProgress: (Float) -> Unit,
    ): UploadOutcome {
        var networkLost = false
        // 会话 id 在 init 返回后才存在；失败时要把它带回重试队列。
        val sessionId = AtomicReference(resumeUploadId)
        return coroutineScope {
            val upload = async {
                try {
                    if (entry.size > ChunkedUploader.CHUNK_SIZE) {
                        withTimeout(chunkedTimeoutMs(entry.size)) {
                            app.fileRepo.uploadFileResumable(
                                path = targetDir,
                                contentResolver = app.contentResolver,
                                uri = entry.uri,
                                fileName = fileName,
                                size = entry.size,
                                mimeType = entry.mimeType,
                                resumeUploadId = resumeUploadId,
                                onProgress = onProgress,
                                onSession = { id -> if (id.isNotBlank()) sessionId.set(id) },
                            )
                        }
                    } else {
                        withTimeout(uploadTimeoutMs(entry.size)) {
                            app.fileRepo.uploadFile(
                                path = targetDir,
                                contentResolver = app.contentResolver,
                                uri = entry.uri,
                                fileName = fileName,
                                size = entry.size,
                                mimeType = entry.mimeType,
                                onProgress = onProgress,
                            )
                        }
                    }
                    UploadOutcome.Success
                } catch (e: TimeoutCancellationException) {
                    UploadOutcome.Timeout(e, sessionId.get())
                } catch (e: CancellationException) {
                    throw e
                } catch (e: Exception) {
                    UploadOutcome.Failure(e, sessionId.get())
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
        uploadId: String? = null,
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
            // 保留分片会话：下一轮只补传没落盘的分片。
            uploadId = uploadId ?: queue[entry.relativePath]?.uploadId,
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

    /**
     * 单个文件上传的硬超时，随文件体积放大。
     *
     * 旧实现是固定 5 分钟，但那层超时根本轮不到：OkHttp 自己的 60 秒读超时
     * 会先触发，于是每个 7–10MB 的原图都以 SocketTimeoutException 结束。
     * 现在上传走独立的 OkHttp（读/写各 10 分钟），这里按「最低可接受速率」
     * 换算真正的时间上限：小文件 3 分钟起步，大视频可以到 20 分钟。
     */
    private fun uploadTimeoutMs(size: Long): Long {
        val bySize = if (size <= 0) 0L else size / MIN_UPLOAD_BYTES_PER_SEC * 1000
        return bySize.coerceIn(MIN_UPLOAD_TIMEOUT_MS, MAX_UPLOAD_TIMEOUT_MS)
    }

    /**
     * 分片上传的整文件超时。比整包更宽松，因为中断的代价不再是「从 0 重传」：
     * 已落盘的分片服务端记着，下一轮只补缺失部分。真正的卡死由分片级的速率
     * 预算（[ChunkedUploader]）识别，这里只是兜底，避免一轮同步无限期挂着。
     */
    private fun chunkedTimeoutMs(size: Long): Long =
        maxOf(uploadTimeoutMs(size), CHUNKED_MIN_TIMEOUT_MS)

    companion object {
        /** 同时进行的上传数。局域网下 3 路足以跑满千兆，又不会压垮低配 NAS。 */
        private const val UPLOAD_CONCURRENCY = 3

        /** 连续这么多个文件超时且一个都没成功，就判定链路不可用、中止本轮。 */
        private const val TIMEOUT_BREAKER = 3

        /** 进度上报的步进阈值，避免每个 64KB 都刷一次通知。 */
        private const val PROGRESS_EPSILON = 0.02f

        /** 暂停态下轮询「路由是否可用了」的间隔。 */
        private const val ROUTE_POLL_MS = 2_000L

        /** 暂停态下强制重探内网地址的间隔（选择器自身缓存 30s）。 */
        private const val PROBE_RETRY_MS = 10_000L

        /**
         * 计算单文件超时时假定的最低速率（256KB/s）。低于这个速度的传输
         * 已经属于「不可用」，宁可失败也不无限期占着队列。
         */
        private const val MIN_UPLOAD_BYTES_PER_SEC = 256L * 1024

        private const val MIN_UPLOAD_TIMEOUT_MS = 180_000L // 3 分钟
        private const val MAX_UPLOAD_TIMEOUT_MS = 1_200_000L // 20 分钟

        /** 分片上传的兜底上限；中断可续传，所以可以给得更宽。 */
        private const val CHUNKED_MIN_TIMEOUT_MS = 1_800_000L // 30 分钟

        private const val AUTH_EXPIRED_MESSAGE = "登录已失效，同步中止"
        private const val CANCELLED_MESSAGE = "同步已取消"
    }
}
