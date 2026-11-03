<script>
  import { onMount, onDestroy, createEventDispatcher } from 'svelte'
  import {
    listMounts, startDedupScan, dedupStatus, cancelDedupScan,
    dedupGroups, dedupStats, resolveDedup, thumbUrl, previewUrl, indexStatus
  } from '../lib/api.js'
  import FilePreview from './FilePreview.svelte'
  import TrashPanel from './TrashPanel.svelte'

  const dispatch = createEventDispatcher()

  const IMAGE_EXT = /\.(jpe?g|png|gif|webp|bmp|heic|heif)$/i
  // 视频由服务端 ffmpeg 抽帧当封面（手机拍的 4K 多是 HEVC 10bit，浏览器
  // 解不了码，前端 <video> 连首帧都出不来）。抽帧失败时只显示播放图标。
  const VIDEO_EXT = /\.(mp4|m4v|mkv|avi|mov|webm|wmv|flv|ts|m2ts|mts|3gp|mpg|mpeg)$/i
  const AUDIO_EXT = /\.(mp3|wav|flac|ogg|aac|m4a)$/i

  let mounts = []
  let selected = []
  let job = null
  let timer = null
  let loading = false
  let scanning = false
  let error = ''
  let stats = null
  let groups = []
  let total = 0
  let page = 1
  let pageSize = 20
  let keepOf = {}
  let mode = 'delete'
  let busy = ''
  let lastResult = ''
  let previewFile = null
  // 抽帧失败的视频路径。后端对不支持的容器会返回 404，img 报错后这里记一笔，
  // 之后只渲染播放图标，避免每次重渲染都再裂一次图。
  let posterFailed = {}
  let showTrash = false

  $: running = job && (job.state === 'RUNNING' || job.state === 'PENDING')
  $: percent = running && job.total > 0 ? Math.min(100, (job.done / job.total) * 100) : 0
  $: pageCount = Math.max(1, Math.ceil(total / pageSize))

  onMount(async () => {
    await loadMounts()
    await Promise.all([loadStats(), loadGroups()])
  })

  onDestroy(() => stopPolling())

  // 默认只勾「已有索引的挂载点」——那通常就是用户真正的媒体库。
  //
  // 全选看着直观，但把 dev/代码库这类几万文件的目录也纳入，一次扫描要算几十分钟，
  // 而用户第一眼看到的却是「0 个文件已处理」，像是坏了。没有索引信息时退回全选。
  async function loadMounts() {
    try {
      mounts = (await listMounts()) || []
      const saved = JSON.parse(localStorage.getItem('dedup_scope') || 'null')
      const names = mounts.map(m => m.name)
      if (Array.isArray(saved)) {
        selected = names.filter(n => saved.includes(n))
      } else {
        let indexed = []
        try {
          const st = await indexStatus()
          indexed = (st?.mounts || []).filter(m => m.total > 0).map(m => m.name)
        } catch {
          indexed = []
        }
        selected = indexed.length > 0 ? names.filter(n => indexed.includes(n)) : names
      }
      if (selected.length === 0) selected = names
    } catch (e) {
      mounts = []
    }
  }

  function toggleMount(name) {
    selected = selected.includes(name) ? selected.filter(n => n !== name) : [...selected, name]
    localStorage.setItem('dedup_scope', JSON.stringify(selected))
  }

  function toggleAll() {
    selected = selected.length === mounts.length ? [] : mounts.map(m => m.name)
    localStorage.setItem('dedup_scope', JSON.stringify(selected))
  }

  async function loadStats() {
    try {
      stats = await dedupStats()
    } catch {
      stats = null
    }
  }

  async function loadGroups() {
    loading = true
    try {
      const r = await dedupGroups(page, pageSize, 0)
      groups = r.items || []
      total = r.total || 0
      keepOf = {}
      for (const g of groups) keepOf[g.id] = defaultKeep(g)
    } catch (e) {
      error = e.message
    }
    loading = false
  }

  // 统一成员结构：新接口给 member_infos（带 mtime），老数据只有 members。
  // 渲染和默认保留都走这里，避免两处各自判空。
  function memberList(g) {
    if (g.member_infos?.length) return g.member_infos
    return (g.members || []).map(p => ({ path: p, mtime: 0 }))
  }

  // 默认保留修改时间最早的一份：同步工具、多次导入产生的副本时间戳更晚，
  // 最早的那份通常就是原始文件。mtime 缺失（0）时排在最后而不是当成最早，
  // 否则一堆 0 会顶掉真正最早的原始文件。
  function defaultKeep(g) {
    const list = memberList(g)
    if (!list.length) return ''
    return [...list].sort((a, b) => {
      const ta = a.mtime || 0
      const tb = b.mtime || 0
      if (ta !== tb) {
        if (!ta) return 1
        if (!tb) return -1
        return ta - tb
      }
      // 时间相同时退回路径最短，再退回字典序，保证结果稳定可预期。
      return a.path.length - b.path.length || a.path.localeCompare(b.path)
    })[0].path
  }

  function fmtTime(ms) {
    if (!ms) return '时间未知'
    const d = new Date(ms)
    const pad = n => String(n).padStart(2, '0')
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`
  }

  // 非图片文件没有缩略图，用扩展名占位，避免整行左边缘参差不齐。
  // 同组成员内容相同，抽出来的封面必然一样：统一用第一个成员的地址，
  // 浏览器只发一次请求，省掉 N-1 次 ffmpeg。
  //
  // 这是打开面板时最吃 CPU 的部分——一页 20 组、每组 2~3 个视频，逐个抽帧
  // 就是几十个 ffmpeg 进程排队，前台请求全被拖慢。
  function posterPath(g) {
    const list = memberList(g)
    return list.length ? list[0].path : ''
  }

  function fileExt(p) {
    const i = p.lastIndexOf('.')
    return i > 0 ? p.slice(i + 1).toUpperCase().slice(0, 4) : 'FILE'
  }

  async function startScan() {
    error = ''
    lastResult = ''
    if (selected.length === 0) {
      error = '请至少选择一个扫描范围'
      return
    }
    scanning = true
    try {
      job = await startDedupScan(selected)
      startPolling()
    } catch (e) {
      error = e.message
    }
    scanning = false
  }

  function startPolling() {
    if (timer || !job) return
    timer = setInterval(async () => {
      try {
        job = await dedupStatus(job.id)
        if (job.state !== 'RUNNING' && job.state !== 'PENDING') {
          stopPolling()
          if (job.state === 'FAILED') error = job.message || '扫描失败'
          job = null
          page = 1
          await Promise.all([loadStats(), loadGroups()])
        }
      } catch {
        stopPolling()
        job = null
      }
    }, 2000)
  }

  function stopPolling() {
    if (timer) {
      clearInterval(timer)
      timer = null
    }
  }

  async function cancelScan() {
    if (!job) return
    try {
      await cancelDedupScan(job.id)
    } catch (e) {
      error = e.message
    }
  }

  function removeList(g) {
    const keep = keepOf[g.id]
    return (g.members || []).filter(p => p !== keep)
  }

  // 三种处理方式的可逆性差别很大，确认文案必须分开写：
  // delete 进回收站，按原虚拟路径可以恢复；purge 直接 unlink，没有回收站；
  // hardlink 是拿保留文件覆盖待删路径，原数据当场消失。
  function modeTip(m) {
    if (m === 'delete') return '文件将移入回收站，可按原路径恢复。'
    if (m === 'purge') return '⚠️ 直接删除不进回收站，删除后无法恢复。'
    return '⚠️ 硬链接不可撤销：被合并的路径会直接指向保留文件的数据，原内容立即消失，回收站救不回来。'
  }

  function modeVerb(m) {
    if (m === 'delete') return '移入回收站'
    if (m === 'purge') return '直接删除'
    return '合并为硬链接'
  }

  async function resolveGroup(g) {
    const keep = keepOf[g.id]
    const remove = removeList(g)
    if (!keep || remove.length === 0) return

    const label = modeVerb(mode)
    if (!confirm(`将 ${remove.length} 个副本${label}，保留：\n${keep}\n\n${modeTip(mode)}\n\n确认执行？`)) return

    busy = g.id
    error = ''
    try {
      const r = await resolveDedup(keep, remove, mode)
      lastResult = `${mode === 'hardlink' ? '已合并' : '已清理'} ${r.merged?.length || 0} 个，释放 ${fmtSize(r.freed_bytes || 0)}` +
        (r.failed?.length ? `，失败 ${r.failed.length} 个` : '')
      groups = groups.filter(x => x.id !== g.id)
      total = Math.max(0, total - 1)
      await loadStats()
      if (groups.length === 0 && total > 0) await loadGroups()
    } catch (e) {
      error = e.message
    }
    busy = ''
  }

  // 批量按默认策略处理：每组保留默认那一份，其余按当前模式处理。
  // 这是不可逆操作里风险最高的一条，确认框里把「组数 / 文件数 / 可释放」都摊开。
  async function resolveAll() {
    if (groups.length === 0) return
    let files = 0
    let bytes = 0
    for (const g of groups) {
      const n = removeList(g).length
      files += n
      bytes += g.size * n
    }
    const label = modeVerb(mode)
    if (!confirm(
      `当前页 ${groups.length} 组重复，共 ${files} 个副本将被${label}，可释放 ${fmtSize(bytes)}。\n\n` +
      `每组保留修改时间最早的一份。\n${modeTip(mode)}\n\n确认执行？`
    )) return

    busy = 'all'
    error = ''
    let done = 0
    let freed = 0
    let failed = 0
    for (const g of groups) {
      const keep = keepOf[g.id]
      const remove = removeList(g)
      if (!keep || remove.length === 0) continue
      try {
        const r = await resolveDedup(keep, remove, mode)
        done += r.merged?.length || 0
        freed += r.freed_bytes || 0
        failed += r.failed?.length || 0
      } catch {
        failed += remove.length
      }
    }
    lastResult = `已处理 ${done} 个文件，释放 ${fmtSize(freed)}` + (failed ? `，失败 ${failed} 个` : '')
    busy = ''
    page = 1
    await Promise.all([loadStats(), loadGroups()])
  }

  function goPage(p) {
    if (p < 1 || p > pageCount || p === page) return
    page = p
    loadGroups()
  }

  function fmtSize(bytes) {
    if (!bytes) return '0 B'
    const units = ['B', 'KB', 'MB', 'GB', 'TB']
    const i = Math.floor(Math.log(bytes) / Math.log(1024))
    return (bytes / Math.pow(1024, i)).toFixed(i > 0 ? 1 : 0) + ' ' + units[i]
  }

  function baseName(p) {
    return p.split('/').pop()
  }

  // 复用 FilePreview 播放视频/音频：它内部用 previewUrl 拉流，后端 Preview
  // 走 http.ServeContent，支持 Range，可以拖动进度条。
  //
  // mtime 一起带过去当缓存版本号：内容没变时 URL 不变，浏览器能接着用已缓冲
  // 的字节；关掉再打开不用从头拉一遍。
  function openPreview(path, mtime) {
    previewFile = { path, name: baseName(path), is_dir: false, mtime }
  }

  function close(e) {
    if (e && e.target !== e.currentTarget) return
    dispatch('close')
  }
</script>

<div class="overlay" on:click={close} role="presentation">
  <div class="panel" role="dialog" aria-label="重复文件">
    <div class="panel-head">
      <div class="title">
        重复文件
        {#if stats?.groups}
          <span class="pill warn">{stats.groups.groups} 组 · 可释放 {fmtSize(stats.groups.reclaimable)}</span>
        {/if}
      </div>
      <div class="head-actions">
        <button class="btn btn-ghost btn-sm" on:click={() => (showTrash = true)}>回收站</button>
        <button class="btn btn-ghost btn-sm" on:click={() => dispatch('close')}>关闭</button>
      </div>
    </div>

    <div class="scope">
      <div class="scope-head">
        <span>扫描范围（只扫描勾选的目录）</span>
        <button class="btn btn-ghost btn-sm" on:click={toggleAll} disabled={running}>
          {selected.length === mounts.length ? '全不选' : '全选'}
        </button>
      </div>
      <div class="scope-list">
        {#each mounts as m}
          <label class="scope-item" class:off={!selected.includes(m.name)}>
            <input type="checkbox" checked={selected.includes(m.name)} disabled={running}
              on:change={() => toggleMount(m.name)} />
            <span class="scope-name">{m.name}</span>
            <span class="scope-path" title={m.path}>{m.path}</span>
          </label>
        {/each}
      </div>
      <div class="scope-tip">
        默认只勾选已建索引的目录。范围越小越快：扫描要读取文件内容算指纹，
        代码库、备份这类大目录请按需勾选。
      </div>
    </div>

    <div class="action-row">
      {#if running}
        <button class="btn btn-ghost btn-sm" on:click={cancelScan}>取消扫描</button>
      {:else}
        <button class="btn btn-primary btn-sm" on:click={startScan} disabled={scanning || selected.length === 0}>
          {scanning ? '启动中…' : '开始扫描'}
        </button>
      {/if}
      <span class="mode">
        处理方式：
        <label><input type="radio" bind:group={mode} value="delete" /> 删除（进回收站）</label>
        <label><input type="radio" bind:group={mode} value="purge" /> 直接删除</label>
        <label><input type="radio" bind:group={mode} value="hardlink" /> 合并为硬链接</label>
      </span>
    </div>

    {#if running}
      <div class="progress">
        <div class="bar" style="width: {percent}%"></div>
        <span class="progress-text">{job.message || '扫描中'} · {percent.toFixed(0)}%</span>
      </div>
    {/if}

    {#if error}
      <div class="error">{error}</div>
    {/if}
    {#if lastResult}
      <div class="ok-msg">{lastResult}</div>
    {/if}

    {#if loading}
      <div class="state"><div class="spinner"></div></div>
    {:else if groups.length === 0}
      {#if running}
        <div class="state">扫描进行中，结果会在完成后显示。</div>
      {:else if stats?.groups?.last_scan_at}
        <div class="state">
          没有重复文件。上次扫描：{new Date(stats.groups.last_scan_at).toLocaleString()}
        </div>
      {:else}
        <div class="state">还没有扫描记录。选择范围后点「开始扫描」。</div>
      {/if}
    {:else}
      <div class="result-head">
        共 {total} 组重复，当前第 {page}/{pageCount} 页
        <button class="btn btn-danger btn-sm" on:click={resolveAll} disabled={!!busy}>
          {busy === 'all' ? '处理中…' : `清理本页（${groups.length} 组）`}
        </button>
      </div>

      <div class="groups">
        {#each groups as g (g.id)}
          <div class="group">
            <div class="group-head">
              <span class="group-size">{fmtSize(g.size)} × {g.member_count}</span>
              <span class="group-reclaim">可释放 {fmtSize(g.reclaimable)}</span>
              <button class="btn btn-ghost btn-sm" on:click={() => resolveGroup(g)}
                disabled={!!busy || removeList(g).length === 0}>
                {busy === g.id ? '处理中…' : (mode === 'hardlink' ? '合并本组' : '清理本组')}
              </button>
            </div>
            <div class="members">
              {#each memberList(g) as m (m.path)}
                <label class="member" class:keep={keepOf[g.id] === m.path}>
                  <input type="radio" bind:group={keepOf[g.id]} value={m.path} />
                  {#if IMAGE_EXT.test(m.path)}
                    <button type="button" class="thumb thumb-play"
                      on:click|stopPropagation|preventDefault={() => openPreview(m.path, m.mtime)}
                      title="点击查看大图">
                      <img class="thumb-poster" src={thumbUrl(m.path)} alt="" loading="lazy" />
                    </button>
                  {:else if VIDEO_EXT.test(m.path)}
                    <button type="button" class="thumb thumb-play"
                      on:click|stopPropagation|preventDefault={() => openPreview(m.path, m.mtime)}
                      title="点击播放预览">
                      {#if !posterFailed[posterPath(g)]}
                        <img class="thumb-poster" src={thumbUrl(posterPath(g))} alt="" loading="lazy"
                          on:error={() => (posterFailed = { ...posterFailed, [posterPath(g)]: true })} />
                      {/if}
                      <span class="play-badge">
                        <svg width="13" height="13" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
                          <path d="M8 5v14l11-7z" />
                        </svg>
                      </span>
                    </button>
                  {:else if AUDIO_EXT.test(m.path)}
                    <button type="button" class="thumb thumb-play"
                      on:click|stopPropagation|preventDefault={() => openPreview(m.path, m.mtime)}
                      title="点击播放预览">
                      <svg width="22" height="22" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
                        <path d="M8 5v14l11-7z" />
                      </svg>
                    </button>
                  {:else}
                    <span class="thumb thumb-file">{fileExt(m.path)}</span>
                  {/if}
                  <span class="member-main">
                    <span class="member-path" title={m.path}>{m.path}</span>
                    <span class="member-time">{fmtTime(m.mtime)}</span>
                  </span>
                  <span class="member-tag" class:tag-keep={keepOf[g.id] === m.path}>
                    {keepOf[g.id] === m.path ? '保留' : '清理'}
                  </span>
                </label>
              {/each}
            </div>
          </div>
        {/each}
      </div>

      {#if pageCount > 1}
        <div class="pager">
          <button class="btn btn-ghost btn-sm" on:click={() => goPage(page - 1)} disabled={page <= 1}>上一页</button>
          <span>{page} / {pageCount}</span>
          <button class="btn btn-ghost btn-sm" on:click={() => goPage(page + 1)} disabled={page >= pageCount}>下一页</button>
        </div>
      {/if}
    {/if}
  </div>
</div>

{#if previewFile}
  <FilePreview file={previewFile} on:close={() => (previewFile = null)} />
{/if}

{#if showTrash}
  <TrashPanel on:close={() => (showTrash = false)} />
{/if}

<style>
  .overlay {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.35);
    z-index: 400;
    display: flex;
    align-items: flex-start;
    justify-content: center;
    padding: 48px 16px 16px;
    overflow-y: auto;
  }
  .panel {
    width: min(960px, 100%);
    background: var(--surface);
    border-radius: 12px;
    box-shadow: var(--shadow-lg);
    padding: 16px;
    display: flex;
    flex-direction: column;
    gap: 12px;
  }
  .panel-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
  }
  .head-actions { display: flex; gap: 6px; }
  .title {
    display: flex;
    align-items: center;
    gap: 8px;
    font-weight: 600;
  }
  .pill {
    font-size: 0.75rem;
    font-weight: 500;
    padding: 2px 8px;
    border-radius: 999px;
  }
  .pill.warn { background: rgba(245, 158, 11, 0.14); color: var(--warning); }

  .scope {
    border: 1px solid var(--border);
    border-radius: var(--radius);
    padding: 10px 12px;
    background: var(--surface2);
    display: flex;
    flex-direction: column;
    gap: 8px;
  }
  .scope-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    font-size: 0.85rem;
    color: var(--text2);
  }
  .scope-list {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(260px, 1fr));
    gap: 6px;
  }
  .scope-item {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 6px 8px;
    border-radius: var(--radius);
    background: var(--surface);
    border: 1px solid var(--border);
    font-size: 0.85rem;
    cursor: pointer;
    overflow: hidden;
  }
  .scope-item.off { opacity: 0.55; }
  .scope-name { font-weight: 500; }
  .scope-path {
    flex: 1;
    font-size: 0.72rem;
    color: var(--text2);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    direction: rtl;
    text-align: left;
  }
  .scope-tip { font-size: 0.75rem; color: var(--text2); }

  .action-row {
    display: flex;
    align-items: center;
    gap: 16px;
    flex-wrap: wrap;
    font-size: 0.85rem;
    color: var(--text2);
  }
  .mode { display: flex; align-items: center; gap: 12px; }
  .mode label { display: flex; align-items: center; gap: 4px; cursor: pointer; }

  .progress {
    position: relative;
    height: 22px;
    background: var(--surface2);
    border-radius: 999px;
    overflow: hidden;
  }
  .progress .bar {
    height: 100%;
    background: var(--primary);
    transition: width 0.4s;
  }
  .progress-text {
    position: absolute;
    inset: 0;
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 0.75rem;
    color: var(--text);
  }

  .error {
    padding: 10px 12px;
    border-radius: var(--radius);
    background: rgba(239, 68, 68, 0.1);
    color: var(--danger);
    font-size: 0.9rem;
  }
  .ok-msg {
    padding: 10px 12px;
    border-radius: var(--radius);
    background: rgba(34, 197, 94, 0.1);
    color: var(--success);
    font-size: 0.9rem;
  }

  .result-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    font-size: 0.82rem;
    color: var(--text2);
  }

  .groups { display: flex; flex-direction: column; gap: 10px; max-height: 56vh; overflow-y: auto; }
  .group {
    border: 1px solid var(--border);
    border-radius: var(--radius);
    padding: 8px 10px;
    display: flex;
    flex-direction: column;
    gap: 6px;
  }
  .group-head {
    display: flex;
    align-items: center;
    gap: 12px;
    font-size: 0.8rem;
    color: var(--text2);
  }
  .group-size { font-weight: 600; color: var(--text); }
  .group-reclaim { flex: 1; }

  .members { display: flex; flex-direction: column; gap: 4px; }
  .member {
    display: flex;
    align-items: center;
    gap: 10px;
    padding: 6px 8px;
    border-radius: 6px;
    font-size: 0.8rem;
    cursor: pointer;
  }
  .member:hover { background: var(--surface2); }
  .member.keep { background: rgba(34, 197, 94, 0.08); }
  .thumb {
    width: 56px;
    height: 56px;
    object-fit: cover;
    border-radius: 4px;
    flex: 0 0 auto;
    background: var(--surface2);
  }
  .thumb-file {
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 0.62rem;
    font-weight: 600;
    color: var(--text2);
    letter-spacing: 0.02em;
  }
  /* 视频/音频没有图片缩略图：视频用服务端抽的帧当封面，上面叠一个播放角标；
     音频只有播放三角。抽帧失败时封面不渲染，退化成黑底 + 三角。 */
  .thumb-play {
    position: relative;
    overflow: hidden;
    border: none;
    padding: 0;
    cursor: pointer;
    color: #fff;
    background: #111;
    display: flex;
    align-items: center;
    justify-content: center;
  }
  .thumb-poster {
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    object-fit: cover;
  }
  .play-badge {
    position: relative;
    width: 26px;
    height: 26px;
    border-radius: 50%;
    background: rgba(0, 0, 0, 0.55);
    display: flex;
    align-items: center;
    justify-content: center;
    transition: background 0.15s;
  }
  .thumb-play:hover .play-badge { background: rgba(0, 0, 0, 0.8); }
  .member-main {
    flex: 1;
    display: flex;
    flex-direction: column;
    gap: 2px;
    min-width: 0;
  }
  .member-path {
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .member-time { font-size: 0.72rem; color: var(--text2); }
  .member-tag { font-size: 0.72rem; color: var(--text2); flex: 0 0 auto; }
  .member-tag.tag-keep { color: #16a34a; font-weight: 600; }

  .pager {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 12px;
    font-size: 0.85rem;
    color: var(--text2);
  }

  .state {
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 40px 16px;
    color: var(--text2);
    font-size: 0.9rem;
    text-align: center;
  }
</style>
