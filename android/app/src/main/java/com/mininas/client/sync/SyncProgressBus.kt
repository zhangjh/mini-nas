package com.mininas.client.sync

import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.update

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
    val succeeded: Int = 0,
    val failed: Int = 0,
    val skipped: Int = 0,
    val message: String = "",
) {
    enum class Phase { IDLE, SCANNING, UPLOADING, PAUSED, DONE, FAILED, CANCELLED }

    /**
     * Continuous 0..1 progress for the whole run, including the file that is
     * currently in flight. [current] is incremented *before* a file starts, so
     * `current - 1` counts finished files and [fileProgress] adds the partial
     * progress of the one being uploaded. Without this the progress bar only
     * jumped once per finished file, which looked frozen on large uploads.
     */
    val fraction: Float
        get() {
            if (total <= 0) return 0f
            val finished = (current - 1).coerceAtLeast(0) + fileProgress.coerceIn(0f, 1f)
            return (finished / total).coerceIn(0f, 1f)
        }

    /** Number of files represented by [fraction] — used for aggregate headers. */
    val completedFiles: Float
        get() = (current - 1).coerceAtLeast(0) + fileProgress.coerceIn(0f, 1f)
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
