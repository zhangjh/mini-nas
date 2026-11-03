const BASE = '/api'

let token = localStorage.getItem('token')
let _onAuthError = null

export function setToken(t) {
  token = t
  if (t) localStorage.setItem('token', t)
  else localStorage.removeItem('token')
}

export function getToken() {
  return token
}

export function isAuthenticated() {
  return !!token
}

export function setOnAuthError(cb) {
  _onAuthError = cb
}

function handleAuthError(msg) {
  token = null
  localStorage.removeItem('token')
  if (_onAuthError) _onAuthError()
  throw new Error(msg || '登录已过期，请重新登录')
}

async function request(method, path, opts = {}) {
  const headers = { ...opts.headers }
  if (token) headers['Authorization'] = `Bearer ${token}`
  if (opts.body && typeof opts.body === 'object' && !(opts.body instanceof FormData)) {
    headers['Content-Type'] = 'application/json'
  }

  const res = await fetch(`${BASE}${path}`, {
    method,
    headers,
    body: opts.body,
    signal: opts.signal
  })

  if (res.status === 401) {
    handleAuthError()
  }

  const ct = res.headers.get('content-type') || ''
  if (ct.includes('application/json')) {
    const data = await res.json()
    if (!data.ok) throw new Error(data.error || 'Request failed')
    return data.data
  }

  if (!res.ok) {
    const text = await res.text().catch(() => '')
    throw new Error(text || `HTTP ${res.status}`)
  }

  return res
}

export function login(username, password) {
  return request('POST', '/auth/login', {
    body: JSON.stringify({ username, password })
  })
}

export function register(username, password) {
  return request('POST', '/auth/register', {
    body: JSON.stringify({ username, password })
  })
}

export function authStatus() {
  return request('GET', '/auth/status')
}

export function listFiles(path, opts = {}) {
  const params = new URLSearchParams()
  if (path) params.set('path', path)
  if (opts.page) params.set('page', opts.page)
  if (opts.pageSize) params.set('page_size', opts.pageSize)
  if (opts.sortBy) params.set('sort_by', opts.sortBy)
  if (opts.sortDesc) params.set('sort_desc', opts.sortDesc)
  return request('GET', `/files?${params}`)
}

export function getFileInfo(path) {
  return request('GET', `/files/info?path=${encodeURIComponent(path)}`)
}

export function searchFiles(q, path) {
  const params = new URLSearchParams({ q })
  if (path) params.set('path', path)
  return request('GET', `/files/search?${params}`)
}

export function uploadFile(path, file, onProgress) {
  return new Promise((resolve, reject) => {
    const form = new FormData()
    form.append('file', file)

    const xhr = new XMLHttpRequest()
    xhr.open('POST', `${BASE}/files/upload?path=${encodeURIComponent(path || '')}`)

    if (token) xhr.setRequestHeader('Authorization', `Bearer ${token}`)

    xhr.upload.onprogress = (e) => {
      if (onProgress && e.lengthComputable) {
        onProgress(e.loaded / e.total)
      }
    }

    xhr.onload = () => {
      if (xhr.status === 401) {
        handleAuthError()
      }
      try {
        const data = JSON.parse(xhr.responseText)
        if (data.ok) resolve(data.data)
        else reject(new Error(data.error))
      } catch (e) {
        reject(new Error('Upload failed'))
      }
    }

    xhr.onerror = () => reject(new Error('Network error'))
    xhr.send(form)
  })
}

export function downloadFile(path) {
  const url = `${BASE}/files/download?path=${encodeURIComponent(path)}`
  const a = document.createElement('a')
  a.href = url
  if (token) {
    const xhr = new XMLHttpRequest()
    xhr.open('GET', url, true)
    xhr.setRequestHeader('Authorization', `Bearer ${token}`)
    xhr.responseType = 'blob'
    xhr.onload = () => {
      if (xhr.status === 401) {
        handleAuthError()
      }
      const blob = xhr.response
      const blobUrl = URL.createObjectURL(blob)
      const link = document.createElement('a')
      link.href = blobUrl
      link.download = path.split('/').pop()
      link.click()
      URL.revokeObjectURL(blobUrl)
    }
    xhr.send()
  }
}

// previewUrl 生成预览地址。
//
// version 决定缓存能否复用：传文件 mtime 时，内容没变 URL 就不变，浏览器可以
// 接着用已缓冲的字节；不传则退化为当前时间戳，等于每次都是全新资源。
//
// 视频尤其在意这一点——1.3GB 的片子如果每次打开都换 URL，浏览器会把缓冲
// 全丢掉从头 Range 一遍，关掉再开等于重下。
export function previewUrl(path, version) {
  const params = new URLSearchParams({ path, token: getToken() || '' })
  params.set('t', version || Date.now())
  return `${BASE}/files/preview?${params}`
}

export function thumbUrl(path) {
  const params = new URLSearchParams({ path, token: getToken() || '' })
  return `${BASE}/thumb?${params}`
}

export function mkdir(path) {
  return request('POST', '/mkdir', {
    body: JSON.stringify({ path })
  })
}

export function deleteFile(path) {
  return request('DELETE', '/file', {
    body: JSON.stringify({ path })
  })
}

// 批量删除，返回逐项结果 { deleted, skipped, failed, items: [{ source, status, reason }] }。
export function deleteFiles(paths) {
  return request('POST', '/file/batch-delete', {
    body: JSON.stringify({ paths })
  })
}

export function renameFile(path, newName) {
  return request('PUT', '/file/rename', {
    body: JSON.stringify({ path, new_name: newName })
  })
}

// conflict: 'rename' | 'skip' | 'overwrite'，目标已存在同名项时的处理策略。
// 返回逐项结果 { moved, skipped, failed, items: [{ source, dest, status, reason }] }。
export function moveFiles(paths, dest, conflict = 'rename') {
  return request('POST', '/file/move', {
    body: JSON.stringify({ paths, dest, conflict })
  })
}

export function copyFiles(paths, dest) {
  return request('POST', '/file/copy', {
    body: JSON.stringify({ paths, dest })
  })
}

export function healthCheck() {
  return request('GET', '/health')
}

export function listMounts() {
  return request('GET', '/mounts')
}

export function createMount(name, path) {
  return request('POST', '/mounts', {
    body: JSON.stringify({ name, path })
  })
}

export function updateMount(name, path) {
  return request('PUT', `/mounts?name=${encodeURIComponent(name)}`, {
    body: JSON.stringify({ path })
  })
}

export function deleteMount(name) {
  return request('DELETE', `/mounts?name=${encodeURIComponent(name)}`)
}

export function listSystemDirs(path) {
  return request('GET', `/system/dirs?path=${encodeURIComponent(path || '/')}`)
}

// ---- 语义检索 ----

export function semanticSearch(query, limit = 60, minScore = 0) {
  return request('POST', '/search/semantic', {
    body: JSON.stringify({ query, limit, min_score: minScore })
  })
}

export function similarSearch(path, limit = 60, minScore = 0) {
  return request('POST', '/search/similar', {
    body: JSON.stringify({ path, limit, min_score: minScore })
  })
}

export function indexStatus() {
  return request('GET', '/index/status')
}

export function indexHealth() {
  return request('GET', '/index/health')
}

export function startIndex(full = false, mounts = []) {
  return request('POST', '/index/scan', {
    body: JSON.stringify({ full, mounts })
  })
}

export function cancelIndex(jobId) {
  return request('POST', '/index/cancel', {
    body: JSON.stringify({ job_id: jobId })
  })
}

export function indexJob(jobId) {
  return request('GET', `/index/job?job_id=${encodeURIComponent(jobId)}`)
}

// ---- 重复文件 ----

export function startDedupScan(paths = []) {
  return request('POST', '/dedup/scan', {
    body: JSON.stringify({ paths })
  })
}

export function dedupStatus(jobId) {
  return request('GET', `/dedup/status?job_id=${encodeURIComponent(jobId)}`)
}

export function cancelDedupScan(jobId) {
  return request('POST', `/dedup/cancel?job_id=${encodeURIComponent(jobId)}`)
}

export function dedupGroups(page = 1, pageSize = 20, minReclaim = 0) {
  const params = new URLSearchParams({ page, page_size: pageSize, min_reclaim: minReclaim })
  return request('GET', `/dedup/groups?${params}`)
}

export function dedupStats() {
  return request('GET', '/dedup/stats')
}

export function resolveDedup(keep, remove, mode) {
  return request('POST', '/dedup/resolve', {
    body: JSON.stringify({ keep, remove, mode, confirm: true })
  })
}

// ---- 回收站 ----

export function listTrash() {
  return request('GET', '/trash')
}

export function restoreTrash(ids) {
  return request('POST', '/trash/restore', {
    body: JSON.stringify({ ids })
  })
}

export function purgeTrash(ids) {
  return request('POST', '/trash/purge', {
    body: JSON.stringify({ ids })
  })
}

export function emptyTrash() {
  return request('POST', '/trash/empty', { body: JSON.stringify({}) })
}
