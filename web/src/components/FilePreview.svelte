<script>
  import { createEventDispatcher, onMount } from 'svelte'
  import { previewUrl, thumbUrl } from '../lib/api.js'

  export let file
  export let files = []
  // 外层目录列表是否还有下一页：决定滑到已加载末尾时「下一张」是否仍可点。
  export let hasMore = false
  const dispatch = createEventDispatcher()

  let type = 'unknown'

  $: {
    if (file.is_dir) type = 'dir'
    else if (/\.(jpg|jpeg|png|gif|webp|bmp)$/i.test(file.name)) type = 'image'
    else if (/\.(mp4|m4v|mkv|avi|mov|webm)$/i.test(file.name)) type = 'video'
    else if (/\.(mp3|wav|flac|ogg|aac|m4a)$/i.test(file.name)) type = 'audio'
    else if (/\.pdf$/i.test(file.name)) type = 'pdf'
    else if (/\.(txt|md|log|csv|json|xml|yaml|yml|go|py|js|ts|html|css|java|rs)$/i.test(file.name)) type = 'text'
    else type = 'unknown'
  }

  // Sibling image files for prev/next navigation.
  const imageExt = /\.(jpg|jpeg|png|gif|webp|bmp)$/i
  $: imageFiles = files.filter(f => !f.is_dir && imageExt.test(f.name))
  $: currentIndex = imageFiles.findIndex(f => f.path === file.path)
  $: canNavigate = type === 'image' && imageFiles.length > 1

  function prev() {
    if (currentIndex > 0) dispatch('navigate', imageFiles[currentIndex - 1])
  }
  function next() {
    if (currentIndex < 0) return
    const target = imageFiles[currentIndex + 1]
    if (target) {
      pendingNext = false
      dispatch('navigate', target)
      return
    }
    // 已经是当前已加载集合的最后一张：请求外层补下一页，
    // 数据到达后由下面的 reactive 自动前进，用户不用再点一次。
    pendingNext = true
    dispatch('needmore')
  }

  let textContent = ''
  let loadingText = false
  let mediaError = false
  let mediaLoading = false
  let posterFailed = false
  // 在最后一页的边界点了「下一张」，等外层加载完新数据后自动前进一张。
  let pendingNext = false
  // 缩略图只在原图加载完成前占位。横图缩略图配竖图原图时，背景是 contain
  // 铺满整个展示框，不撤掉就会在竖图两侧留下一圈横图残影。
  let imgLoaded = false

  // 图片加载完成前，先用列表页已经缓存过的小缩略图占位：
  // 原图动辄几 MB（手机 12MP 起），打开预览不该先黑屏等网络。
  // thumbUrl 与文件列表里用的是同一个地址，命中浏览器缓存。
  $: imgStyle = type === 'image' && !imgLoaded
    ? `background-image:url("${thumbUrl(file.path)}")`
    : ''

  // 预取左右相邻图片：轮播点下一张时原图通常已经在 HTTP 缓存里，不用再等。
  // Image 对象必须保留引用，否则未完成的请求可能被浏览器取消。
  // 只预取前后各一张：一张解码后的 12MP 原图占几十 MB，预取太多反而拖慢内存。
  const preloaded = new Map()
  function preloadNeighbors() {
    for (const offset of [1, -1]) {
      const f = imageFiles[currentIndex + offset]
      if (!f) continue
      const url = previewUrl(f.path, f.mod_time || f.mtime)
      if (preloaded.has(url)) continue
      const img = new Image()
      img.decoding = 'async'
      // 相邻图只做预热，别和当前这张抢带宽。
      img.fetchPriority = 'low'
      img.src = url
      preloaded.set(url, img)
      if (preloaded.size > 6) preloaded.delete(preloaded.keys().next().value)
    }
  }

  // 媒体地址只在 file 变化时重算，版本号用文件 mtime。
  //
  // 不能写成内联的 src={previewUrl(file.path)}：previewUrl 里带时间戳，任何
  // 一次组件更新都会生成新 URL，浏览器视为另一个资源，已缓冲的字节全部作废。
  // 对 1.3GB 的视频来说，关掉再打开等于从头 Range 一遍。
  //
  // 用 mtime 当版本号既不会误用旧缓存（文件改了 mtime 就变），又能复用没变过的。
  // mod_time 来自文件列表，mtime 来自去重面板的成员信息。
  $: mediaSrc = previewUrl(file.path, file.mod_time || file.mtime)

  // Reset error state when file changes (e.g. navigating between images).
  $: file, mediaError = false, posterFailed = false, imgLoaded = false, pendingNext = false

  $: if (type === 'image' && imageFiles.length && currentIndex >= 0) preloadNeighbors()

  // 轮播到「已加载集合」末尾前 2 张时，通知外层补下一页：
  // 用户点到本页最后一张时新数据通常已经到位，轮播不会卡在分页边界。
  // 是否还有下一页由外层判断；搜索结果、去重面板没有可翻页的文件集，事件会被忽略。
  $: if (type === 'image' && imageFiles.length && currentIndex >= imageFiles.length - 2) {
    dispatch('needmore')
  }

  // 在页边界点过「下一张」时，新一页数据追加进来后自动前进。
  $: if (pendingNext && imageFiles.length) {
    const target = imageFiles[currentIndex + 1]
    if (target) {
      pendingNext = false
      dispatch('navigate', target)
    }
  }

  function handleMediaError() {
    mediaError = true
  }

  // 直接走 previewUrl 下载：同一源，download 属性生效，文件名用真实名。
  // MKV/AVI 这类容器浏览器常常解不了码，给一条退路，别让用户对着
  // 「视频加载失败」干瞪眼。
  function downloadCurrent() {
    const a = document.createElement('a')
    a.href = previewUrl(file.path)
    a.download = file.name
    a.click()
  }

  onMount(() => {
    if (type === 'text') {
      loadingText = true
      fetch(previewUrl(file.path))
        .then(r => {
          if (!r.ok) throw new Error('HTTP ' + r.status)
          return r.text()
        })
        .then(t => { textContent = t; loadingText = false })
        .catch(() => { textContent = '加载失败'; loadingText = false })
    }
  })

  function close(e) {
    if (e.target === e.currentTarget) dispatch('close')
  }

  function handleKeydown(e) {
    if (e.key === 'Escape') dispatch('close')
    if (canNavigate) {
      if (e.key === 'ArrowLeft') prev()
      if (e.key === 'ArrowRight') next()
    }
  }
</script>

<svelte:window on:keydown={handleKeydown} />

<div class="overlay" on:click={close} role="dialog">
  <div class="preview-container">
    <div class="preview-header">
      <span class="preview-name">{file.name}</span>
      {#if canNavigate}
        <span class="preview-counter">{currentIndex + 1} / {imageFiles.length}</span>
      {/if}
      <button class="btn btn-ghost btn-sm" on:click={() => dispatch('close')}>
        <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><line x1="18" y1="6" x2="6" y2="18"/><line x1="6" y1="6" x2="18" y2="18"/></svg>
      </button>
    </div>
    <div class="preview-body">
      {#if canNavigate}
        <button class="nav-btn nav-prev" on:click={prev} disabled={currentIndex <= 0} title="上一张 (←)">
          <svg width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="15 18 9 12 15 6"/></svg>
        </button>
      {/if}
      {#if type === 'image'}
        {#if mediaError}
          <div class="preview-error">图片加载失败</div>
        {:else}
          <!-- 按文件重建 <img>：同一个元素只换 src 时，浏览器在新图解码完成前
               会继续画旧图，把缩略图占位完全盖住，切换时就会新旧图重叠。
               重建后元素没有旧内容，加载期间直接显示缩略图背景。 -->
          {#key file.path}
            <img src={mediaSrc} alt={file.name} class="preview-image" style={imgStyle}
              decoding="async" on:load={() => (imgLoaded = true)} on:error={handleMediaError} />
          {/key}
        {/if}
      {:else if type === 'video'}
        {#if mediaError}
          <!-- 浏览器解不了码（HEVC Main10、MKV、AVI 常见）时不硬播，
               直接展示服务端 ffmpeg 抽的封面，用户至少能看到画面判断内容。 -->
          <div class="preview-fallback">
            {#if !posterFailed}
              <img class="fallback-poster" src={thumbUrl(file.path)} alt=""
                on:error={() => (posterFailed = true)} />
            {/if}
            <p class="fallback-tip">浏览器无法解码该视频（HEVC / MKV 等格式不受支持），以上为服务端抽取的封面帧</p>
            <button class="btn btn-primary" on:click={downloadCurrent}>下载后用本地播放器打开</button>
          </div>
        {:else}
          <video class="preview-video" src={mediaSrc} controls autoplay preload="metadata"
            on:waiting={() => (mediaLoading = true)}
            on:playing={() => (mediaLoading = false)}
            on:loadeddata={() => (mediaLoading = false)}
            on:error={handleMediaError}></video>
          {#if mediaLoading}
            <div class="media-loading"><div class="spinner"></div></div>
          {/if}
        {/if}
      {:else if type === 'audio'}
        <div class="audio-player">
          {#if mediaError}
            <div class="preview-error">音频加载失败</div>
          {:else}
            <svg width="48" height="48" viewBox="0 0 24 24" fill="none" stroke="var(--primary)" stroke-width="1.5">
              <path d="M9 18V5l12-2v13"/><circle cx="6" cy="18" r="3"/><circle cx="18" cy="16" r="3"/>
            </svg>
            <audio src={mediaSrc} controls autoplay on:error={handleMediaError}></audio>
          {/if}
        </div>
      {:else if type === 'pdf'}
        <iframe class="preview-pdf" src={previewUrl(file.path)} on:error={handleMediaError}></iframe>
      {:else if type === 'text'}
        {#if loadingText}
          <div class="preview-text-loading"><div class="spinner"></div></div>
        {:else}
          <pre class="preview-text">{textContent}</pre>
        {/if}
      {:else}
        <div class="preview-unknown">
          <svg width="48" height="48" viewBox="0 0 24 24" fill="none" stroke="var(--text2)" stroke-width="1.5">
            <path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/>
            <polyline points="14 2 14 8 20 8"/><line x1="16" y1="13" x2="8" y2="13"/><line x1="16" y1="17" x2="8" y2="17"/>
          </svg>
          <p>无法预览此文件格式</p>
          <button class="btn btn-primary" on:click={downloadCurrent}>下载文件</button>
        </div>
      {/if}
      {#if canNavigate}
        <button class="nav-btn nav-next" on:click={next} disabled={currentIndex >= imageFiles.length - 1 && !hasMore} title="下一张 (→)">
          <svg width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="9 18 15 12 9 6"/></svg>
        </button>
      {/if}
    </div>
  </div>
</div>

<style>
  .overlay {
    position: fixed;
    inset: 0;
    background: rgba(0,0,0,0.6);
    /* 全屏预览是叠在最上层的：它可能从去重面板（z-index 400）、语义检索
       （400）这类本身已经很高的浮层里打开，层级必须高过它们。 */
    z-index: 900;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 16px;
  }

  .preview-container {
    background: var(--surface);
    border-radius: 12px;
    width: 100%;
    max-width: 900px;
    max-height: 90vh;
    display: flex;
    flex-direction: column;
    box-shadow: var(--shadow-lg);
    overflow: hidden;
  }

  .preview-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 12px 16px;
    border-bottom: 1px solid var(--border);
    flex-shrink: 0;
  }

  .preview-name {
    font-weight: 600;
    font-size: 0.95rem;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    max-width: 80%;
  }

  .preview-body {
    flex: 1;
    overflow: auto;
    display: flex;
    align-items: center;
    justify-content: center;
    min-height: 200px;
    background: #000;
    position: relative;
  }

  .nav-btn {
    position: absolute;
    top: 50%;
    transform: translateY(-50%);
    z-index: 10;
    background: rgba(0,0,0,0.5);
    color: white;
    border: none;
    border-radius: 50%;
    width: 44px;
    height: 44px;
    display: flex;
    align-items: center;
    justify-content: center;
    cursor: pointer;
    transition: background 0.15s;
    flex-shrink: 0;
  }
  .nav-btn:hover:not(:disabled) { background: rgba(0,0,0,0.8); }
  .nav-btn:disabled { opacity: 0.3; cursor: default; }
  .nav-prev { left: 12px; }
  .nav-next { right: 12px; }

  .preview-counter {
    font-size: 0.8rem;
    color: var(--text2);
    margin-right: 8px;
    flex-shrink: 0;
  }

  .preview-image {
    /* 固定展示框，原图未就绪时缩略图占位才有尺寸可画；
       scale-down 保证不把小于容器的图片放大。 */
    width: 100%;
    height: 80vh;
    object-fit: scale-down;
    background-repeat: no-repeat;
    background-position: center;
    background-size: contain;
  }

  .preview-video {
    width: 100%;
    max-height: 80vh;
  }

  /* 大文件在慢盘上起播要等一会儿，黑屏容易被当成打不开。 */
  .media-loading {
    position: absolute;
    inset: 0;
    display: flex;
    align-items: center;
    justify-content: center;
    background: rgba(0, 0, 0, 0.35);
    pointer-events: none;
  }

  /* 解不了码时的降级视图：用服务端抽的封面替代播放器。 */
  .preview-fallback {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 14px;
    padding: 20px;
    width: 100%;
    background: var(--surface);
  }
  .fallback-poster {
    max-width: 100%;
    max-height: 56vh;
    object-fit: contain;
    border-radius: 6px;
  }
  .fallback-tip {
    font-size: 0.85rem;
    color: var(--text2);
    text-align: center;
    max-width: 520px;
    margin: 0;
  }

  .audio-player {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 20px;
    padding: 40px;
    background: var(--surface);
    width: 100%;
  }
  .audio-player audio { width: 100%; max-width: 400px; }

  .preview-pdf {
    width: 100%;
    height: 80vh;
    border: none;
  }

  .preview-text {
    width: 100%;
    max-height: 80vh;
    overflow: auto;
    padding: 20px;
    font-family: 'SF Mono', 'Fira Code', monospace;
    font-size: 0.85rem;
    line-height: 1.6;
    white-space: pre-wrap;
    word-break: break-all;
    background: #1e1e1e;
    color: #d4d4d4;
  }

  .preview-text-loading {
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 64px;
  }

  .preview-error {
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 64px 20px;
    color: var(--text2);
    font-size: 0.9rem;
    background: var(--surface);
    width: 100%;
  }

  .preview-unknown {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 16px;
    padding: 64px 20px;
    color: var(--text2);
    background: var(--surface);
  }

  @media (max-width: 640px) {
    .overlay { padding: 0; align-items: flex-end; }
    .preview-container {
      max-height: 95vh;
      border-radius: 12px 12px 0 0;
    }
  }
</style>
