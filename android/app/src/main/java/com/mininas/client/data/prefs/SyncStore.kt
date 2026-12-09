package com.mininas.client.data.prefs

import android.content.Context
import androidx.datastore.core.DataStore
import androidx.datastore.preferences.core.Preferences
import androidx.datastore.preferences.core.edit
import androidx.datastore.preferences.core.longPreferencesKey
import androidx.datastore.preferences.core.stringPreferencesKey
import androidx.datastore.preferences.preferencesDataStore
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.map
import kotlinx.serialization.Serializable
import kotlinx.serialization.builtins.ListSerializer
import kotlinx.serialization.json.Json
import java.security.MessageDigest

private val Context.syncDataStore: DataStore<Preferences> by preferencesDataStore(name = "mini_nas_sync")

@Serializable
data class SyncTaskDef(
    val id: String,
    val name: String,
    val sourceUri: String,
    val sourceDisplayName: String,
    val targetPath: String,
    /**
     * When non-null, the task syncs via MediaStore instead of walking the
     * SAF tree. Contains the MediaStore relative-path root (e.g. "DCIM",
     * "Pictures/Screenshots") used to scope the query. Only set when the
     * picked SAF folder maps to a known media directory on API 29+.
     */
    val mediaRoot: String? = null,
) {
    /**
     * Stable key derived from sourceUri + targetPath, used to key the
     * watermark and synced-files manifest in [SyncStore]. This decouples
     * sync progress from the task's lifecycle: deleting and recreating a
     * task for the same source/target pair resumes incrementally instead
     * of doing a full re-sync.
     */
    val syncKey: String
        get() = syncKeyOf(sourceUri, targetPath)
}

/**
 * Computes a stable sync key from a (sourceUri, targetPath) pair via
 * SHA-256. Used to persist sync progress (watermark + manifest) across
 * task deletion/recreation for the same source→target mapping.
 */
fun syncKeyOf(sourceUri: String, targetPath: String): String {
    val input = "$sourceUri|$targetPath"
    val digest = MessageDigest.getInstance("SHA-256").digest(input.toByteArray())
    return digest.joinToString("") { "%02x".format(it) }.take(32)
}

@Serializable
data class SyncHistoryEntry(
    val id: String,
    val taskId: String,
    val relativePath: String,
    val status: String, // "success" | "failed" | "skipped"
    val size: Long = 0,
    val message: String = "",
    val timestamp: Long = System.currentTimeMillis(),
)

/**
 * Record of a file that has been successfully uploaded for a task. Used to
 * skip unchanged files on subsequent (incremental) sync runs without
 * querying the server.
 */
@Serializable
data class SyncedFileEntry(
    val relativePath: String,
    val size: Long,
    val lastModified: Long,
    val syncedAt: Long,
)

/**
 * A file that failed to upload and still needs another attempt.
 *
 * The watermark ([SyncStore.getLastSyncAt]) only records how far the *scan*
 * has progressed. Files older than the watermark are never returned by the
 * collection step again, so anything that failed must be kept here — the
 * next run retries this queue on top of the newly scanned files instead of
 * re-collecting (and re-checking) the whole library.
 */
@Serializable
data class PendingUpload(
    val relativeParent: String,
    val relativePath: String,
    /** Content URI that was used last time; MediaStore and SAF URIs are stable. */
    val uri: String,
    val size: Long,
    val lastModified: Long,
    val mimeType: String,
    val attempts: Int = 1,
    val lastError: String = "",
    /**
     * 分片上传的会话 id。上传中断后带回去，服务端据此跳过已落盘的分片，
     * 下一轮只补传缺失部分。null 表示还没建立过会话（或走单请求上传）。
     */
    val uploadId: String? = null,
)

/**
 * Persists sync task definitions and per-file upload history as JSON in
 * DataStore. History is append-only and capped at [MAX_HISTORY] entries to
 * keep storage bounded.
 */
class SyncStore(private val context: Context) {

    private val json = Json { ignoreUnknownKeys = true }
    private val keyTasks = stringPreferencesKey("tasks_json")
    private val keyHistory = stringPreferencesKey("history_json")
    private val keySyncedPrefix = "synced_files_"
    private val keyLastSyncAtPrefix = "last_sync_at_"
    private val keyPendingPrefix = "pending_upload_"

    val tasks: Flow<List<SyncTaskDef>> = context.syncDataStore.data.map { prefs ->
        prefs[keyTasks]?.let { runCatching { json.decodeFromString(ListSerializer(SyncTaskDef.serializer()), it) }.getOrNull() } ?: emptyList()
    }

    val history: Flow<List<SyncHistoryEntry>> = context.syncDataStore.data.map { prefs ->
        prefs[keyHistory]?.let { runCatching { json.decodeFromString(ListSerializer(SyncHistoryEntry.serializer()), it) }.getOrNull() } ?: emptyList()
    }

    suspend fun addTask(task: SyncTaskDef) {
        context.syncDataStore.edit { prefs ->
            val list = prefs[keyTasks]?.let {
                runCatching { json.decodeFromString(ListSerializer(SyncTaskDef.serializer()), it) }.getOrNull()
            } ?: emptyList()
            prefs[keyTasks] = json.encodeToString(ListSerializer(SyncTaskDef.serializer()), list + task)
        }
    }

    suspend fun removeTask(taskId: String) {
        context.syncDataStore.edit { prefs ->
            val list = prefs[keyTasks]?.let {
                runCatching { json.decodeFromString(ListSerializer(SyncTaskDef.serializer()), it) }.getOrNull()
            } ?: emptyList()
            prefs[keyTasks] = json.encodeToString(ListSerializer(SyncTaskDef.serializer()), list.filterNot { it.id == taskId })
            // Intentionally NOT removing the synced-files manifest and
            // last-sync watermark: they are keyed by (sourceUri, targetPath)
            // via SyncTaskDef.syncKey, not by taskId. Keeping them lets a
            // recreated task for the same source→target pair resume
            // incrementally instead of doing a full re-sync.
        }
    }

    suspend fun appendHistory(entries: List<SyncHistoryEntry>) {
        if (entries.isEmpty()) return
        context.syncDataStore.edit { prefs ->
            val existing = prefs[keyHistory]?.let {
                runCatching { json.decodeFromString(ListSerializer(SyncHistoryEntry.serializer()), it) }.getOrNull()
            } ?: emptyList()
            val merged = (existing + entries).takeLast(MAX_HISTORY)
            prefs[keyHistory] = json.encodeToString(ListSerializer(SyncHistoryEntry.serializer()), merged)
        }
    }

    suspend fun clearHistory() {
        context.syncDataStore.edit { it.remove(keyHistory) }
    }

    /**
     * Loads the synced-files manifest for [syncKey] as a map keyed by
     * relative path. Returns an empty map if none stored yet.
     */
    suspend fun getSyncedFiles(syncKey: String): Map<String, SyncedFileEntry> {
        val prefs = context.syncDataStore.data.first()
        val raw = prefs[stringPreferencesKey(keySyncedPrefix + syncKey)]
        return raw?.let {
            runCatching {
                json.decodeFromString(ListSerializer(SyncedFileEntry.serializer()), it)
                    .associateBy { it.relativePath }
            }.getOrNull() ?: emptyMap()
        } ?: emptyMap()
    }

    /**
     * Replaces the synced-files manifest for [syncKey] with [entries].
     */
    suspend fun saveSyncedFiles(syncKey: String, entries: List<SyncedFileEntry>) {
        context.syncDataStore.edit { prefs ->
            prefs[stringPreferencesKey(keySyncedPrefix + syncKey)] =
                json.encodeToString(ListSerializer(SyncedFileEntry.serializer()), entries)
        }
    }

    /**
     * Returns the max file lastModified timestamp seen during the last
     * successful sync for [syncKey], or 0 if none recorded yet. Used by
     * [SyncEngine] to skip unchanged files during the directory walk
     * itself, avoiding a full re-scan.
     */
    suspend fun getLastSyncAt(syncKey: String): Long {
        val prefs = context.syncDataStore.data.first()
        return prefs[longPreferencesKey(keyLastSyncAtPrefix + syncKey)] ?: 0L
    }

    /**
     * Persists [timestamp] as the new last-sync watermark for [syncKey].
     *
     * The watermark only describes scan progress, not upload success: files
     * that failed are kept in the retry queue ([savePending]) and get
     * another attempt next run. Advancing it regardless of failures is what
     * keeps a single stuck file from forcing a full re-scan forever.
     */
    suspend fun saveLastSyncAt(syncKey: String, timestamp: Long) {
        context.syncDataStore.edit { prefs ->
            prefs[longPreferencesKey(keyLastSyncAtPrefix + syncKey)] = timestamp
        }
    }

    /**
     * Files that failed to upload in earlier runs and are still owed a
     * retry. Empty when everything older than the watermark made it, which
     * is the normal steady state.
     */
    suspend fun getPending(syncKey: String): List<PendingUpload> {
        val prefs = context.syncDataStore.data.first()
        val raw = prefs[stringPreferencesKey(keyPendingPrefix + syncKey)]
        return raw?.let {
            runCatching { json.decodeFromString(ListSerializer(PendingUpload.serializer()), it) }
                .getOrNull()
        } ?: emptyList()
    }

    /**
     * Replaces the retry queue for [syncKey]. Capped at [MAX_PENDING] so a
     * server outage that fails thousands of files cannot grow DataStore
     * without bound — the overflow is simply re-collected by the next full
     * scan (the watermark is not advanced past the cap).
     */
    suspend fun savePending(syncKey: String, entries: List<PendingUpload>) {
        context.syncDataStore.edit { prefs ->
            val key = stringPreferencesKey(keyPendingPrefix + syncKey)
            if (entries.isEmpty()) {
                prefs.remove(key)
            } else {
                prefs[key] = json.encodeToString(
                    ListSerializer(PendingUpload.serializer()),
                    entries.take(MAX_PENDING),
                )
            }
        }
    }

    companion object {
        private const val MAX_HISTORY = 500

        /**
         * Hard cap on the retry queue. Also consulted by [SyncEngine]: once
         * the queue would overflow, the watermark is left alone so the
         * overflow is picked up by a normal scan instead of being dropped.
         */
        internal const val MAX_PENDING = 2000
    }
}
