package com.mininas.client.sync

import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update

/** One file currently being uploaded, with its own 0..1 byte progress. */
data class ActiveFileProgress(
    val relativePath: String,
    val fraction: Float,
)

/**
 * Per-task live progress, broadcast from [SyncEngine] to UI via StateFlow.
 * Keyed by task id.
 */
data class TaskProgress(
    val taskId: String,
    val phase: Phase = Phase.IDLE,
    val current: Int = 0,
    val total: Int = 0,
    val currentFile: String = "",
    val fileProgress: Float = 0f,
    val activeFiles: List<ActiveFileProgress> = emptyList(),
    val succeeded: Int = 0,
    val failed: Int = 0,
    val skipped: Int = 0,
    val message: String = "",
) {
    enum class Phase { IDLE, SCANNING, UPLOADING, PAUSED, DONE, FAILED, CANCELLED }

    /**
     * Continuous 0..1 progress for the whole run.
     *
     * [current] counts *finished* files (success or failure) — it is bumped
     * only after a file's outcome is known, so the bar never claims progress
     * that did not happen. [fileProgress] carries the summed fraction of the
     * files currently in flight (0..concurrency), which keeps the bar moving
     * during a large upload without making it jump backwards when the
     * parallel workers finish out of order. [activeFiles] exposes each
     * in-flight file's own fraction so the UI can still show a per-file
     * percentage while several uploads run in parallel.
     */
    val fraction: Float
        get() {
            if (total <= 0) return 0f
            val done = current + fileProgress.coerceAtLeast(0f)
            return (done / total).coerceIn(0f, 1f)
        }

    /** Number of files represented by [fraction] — used for aggregate headers. */
    val completedFiles: Float
        get() = current + fileProgress.coerceAtLeast(0f)
}

class SyncProgressBus {
    private val _tasks: MutableStateFlow<Map<String, TaskProgress>> = MutableStateFlow(emptyMap())
    val tasks: StateFlow<Map<String, TaskProgress>> = _tasks.asStateFlow()

    fun update(taskId: String, block: (TaskProgress) -> TaskProgress) {
        _tasks.update { map ->
            val cur = map[taskId] ?: TaskProgress(taskId)
            (map + (taskId to block(cur)))
        }
    }

    fun get(taskId: String): TaskProgress? = _tasks.value[taskId]
    fun clear(taskId: String) {
        _tasks.update { it - taskId }
    }
}
