package com.mininas.client.data.api

import okhttp3.Interceptor
import okhttp3.Response

/**
 * Adds `Authorization: Bearer <token>` to every outgoing request when a token
 * is available from the [tokenProvider]. The provider is a synchronous lambda
 * backed by an in-memory cache in [com.mininas.client.data.prefs.SettingsStore]
 * to avoid blocking the OkHttp dispatcher thread on DataStore IO.
 *
 * It also classifies 401 responses, because "unauthorized" only means "the
 * session expired" when the request actually carried a token AND that token is
 * still the current one. Two cases must not invalidate the session:
 *
 * - the request went out **without** a token (e.g. a background sync that
 *   survived a logout; the server answers 401 for missing credentials), and
 * - the token the request used has since been replaced (the user logged in
 *   again while the response was in flight).
 *
 * Without this filter a single stale 401 tears down a freshly established
 * session and bounces the user back to the login screen.
 */
class AuthInterceptor(
    private val tokenProvider: () -> String?,
    private val onSessionExpired: ((expiredToken: String) -> Unit)? = null,
) : Interceptor {

    override fun intercept(chain: Interceptor.Chain): Response {
        val token = tokenProvider()
        val req = if (token.isNullOrBlank()) {
            chain.request()
        } else {
            chain.request().newBuilder()
                .addHeader("Authorization", "Bearer $token")
                .build()
        }
        val response = chain.proceed(req)
        if (response.code == 401 && !token.isNullOrBlank() && tokenProvider() == token) {
            onSessionExpired?.invoke(token)
        }
        return response
    }
}
