package com.mininas.client.sync

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.first

/**
 * Tracks whether the current default network is usable for syncing.
 *
 * When [wifiOnly] is true the network must be unmetered (Wi-Fi/Ethernet);
 * a drop out of Wi-Fi — including the system silently falling back to
 * cellular — makes [available] false, so the sync can pause instead of
 * spending the user's mobile data. When [wifiOnly] is false any network with
 * internet access is accepted, and only a total disconnect pauses the run.
 *
 * [available] is kept up to date by a default-network callback, so the engine
 * can both wait for restoration between files and cancel an in-flight upload
 * the moment the required network disappears.
 */
class SyncNetworkMonitor(
    context: Context,
    private val wifiOnly: Boolean,
) {
    private val connectivity: ConnectivityManager? =
        context.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager

    private val _available = MutableStateFlow(isNetworkAvailable())
    val available: StateFlow<Boolean> = _available.asStateFlow()

    private var started = false

    private val callback = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) = refresh()
        override fun onLost(network: Network) = refresh()
        override fun onCapabilitiesChanged(network: Network, caps: NetworkCapabilities) = refresh()
    }

    fun start() {
        if (started) return
        started = true
        refresh()
        runCatching { connectivity?.registerDefaultNetworkCallback(callback) }
    }

    fun stop() {
        if (!started) return
        started = false
        runCatching { connectivity?.unregisterNetworkCallback(callback) }
    }

    fun isNetworkAvailable(): Boolean {
        val cm = connectivity ?: return false
        val caps = cm.getNetworkCapabilities(cm.activeNetwork) ?: return false
        if (!caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)) return false
        return !wifiOnly || caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED)
    }

    /** Suspends until a usable network is available again. */
    suspend fun awaitAvailable() {
        if (isNetworkAvailable()) return
        available.first { it }
    }

    fun pausedMessage(): String = if (wifiOnly) {
        "未连接 WiFi，同步已暂停，等待 WiFi 恢复…"
    } else {
        "网络已断开，同步已暂停，等待网络恢复…"
    }

    private fun refresh() {
        _available.value = isNetworkAvailable()
    }
}
