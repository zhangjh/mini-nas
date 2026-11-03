<script>
  import { thumbUrl } from '../lib/api.js'
  import { mediaKind } from '../lib/media.js'

  // 列表、网格、去重面板共用同一个缩略图渲染器，避免三处各写一遍
  // 「图片取缩略图 / 视频抽帧 / 失败退化成播放图标」的逻辑。
  // 视频封面统一走服务端 ffmpeg 抽帧（GET /api/thumb）。
  export let path = ''
  export let name = ''
  // poster 可指定别的路径当封面：去重面板里同组视频内容相同，
  // 统一用第一个成员，浏览器只发一次请求，省掉 N-1 次 ffmpeg。
  export let poster = ''
  export let alt = ''
  export let size = 0 // 0 表示铺满父容器
  export let radius = 0
  export let badge = false // 视频叠加播放角标（音频始终是播放三角）

  $: kind = mediaKind(name || path)
  $: src = thumbUrl(poster || path)
  $: style = [
    size ? `width:${size}px;height:${size}px` : '',
    radius ? `border-radius:${radius}px` : ''
  ].filter(Boolean).join(';')

  // 抽帧失败的视频后端返回 404。记住失败的地址，之后只渲染播放图标，
  // 避免每次重渲染都再裂一次图；地址变化时清空，允许重新尝试。
  let failedSrc = ''
  let failed = false
  $: if (src !== failedSrc) {
    failedSrc = src
    failed = false
  }
</script>

<div class="thumb" {style}>
  {#if kind === 'image'}
    {#if !failed}
      <img {src} {alt} loading="lazy" on:error={() => (failed = true)} />
    {:else}
      <svg class="fallback-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true">
        <rect x="3" y="3" width="18" height="18" rx="2" />
        <circle cx="8.5" cy="8.5" r="1.5" />
        <path d="M21 15l-5-5L5 21" />
      </svg>
    {/if}
  {:else if kind === 'video'}
    {#if !failed}
      <img {src} alt="" loading="lazy" on:error={() => (failed = true)} />
    {/if}
    {#if badge}
      <span class="play-badge">
        <svg width="13" height="13" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
          <path d="M8 5v14l11-7z" />
        </svg>
      </span>
    {:else if failed}
      <svg class="fallback-icon" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
        <path d="M8 5v14l11-7z" />
      </svg>
    {/if}
  {:else if kind === 'audio'}
    <svg class="audio-icon" width="22" height="22" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
      <path d="M8 5v14l11-7z" />
    </svg>
  {/if}
</div>

<style>
  .thumb {
    position: relative;
    width: 100%;
    height: 100%;
    display: flex;
    align-items: center;
    justify-content: center;
    overflow: hidden;
    color: #fff;
  }
  img {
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
  .thumb:hover .play-badge {
    background: rgba(0, 0, 0, 0.8);
  }
  .fallback-icon {
    width: 50%;
    height: 50%;
    max-width: 32px;
    max-height: 32px;
    color: var(--text2);
  }
</style>
