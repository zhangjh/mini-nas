<script>
  import { onMount, createEventDispatcher } from 'svelte'
  import { listTrash, restoreTrash, purgeTrash, emptyTrash } from '../lib/api.js'

  const dispatch = createEventDispatcher()

  let items = []
  let totalSize = 0
  let loading = true
  let busy = ''
  let error = ''
  let notice = ''
  let checked = {}

  $: checkedCount = items.filter(i => checked[i.id]).length
  $: checkedBytes = items.filter(i => checked[i.id]).reduce((s, i) => s + i.size, 0)

  onMount(load)

  async function load() {
    loading = true
    error = ''
    try {
      const r = await listTrash()
      items = r.items || []
      totalSize = r.total_size || 0
      checked = {}
    } catch (e) {
      error = e.message
    }
    loading = false
  }

  function toggleAll() {
    checked = checkedCount === items.length
      ? {}
      : Object.fromEntries(items.map(i => [i.id, true]))
  }

  function toggle(id) {
    checked = { ...checked, [id]: !checked[id] }
  }

  async function doRestore(ids) {
    if (!ids.length) return
    if (!confirm(`将 ${ids.length} 个文件恢复到删除前的位置？\n\n原位置已有同名文件的会被跳过，不会覆盖。`)) return
    busy = 'restore'
    error = ''
    notice = ''
    try {
      const r = await restoreTrash(ids)
      notice = `已恢复 ${r.done?.length || 0} 个` + (r.failed?.length ? `，跳过 ${r.failed.length} 个` : '')
      if (r.failed?.length) {
        error = r.failed.slice(0, 3).map(f => `${f.path || f.id}：${f.reason}`).join('\n')
      }
      await load()
    } catch (e) {
      error = e.message
    }
    busy = ''
  }

  async function doPurge(ids) {
    if (!ids.length) return
    if (!confirm(`彻底删除 ${ids.length} 个文件？\n\n⚠️ 这一步不进回收站，删除后无法恢复。`)) return
    busy = 'purge'
    error = ''
    notice = ''
    try {
      const r = await purgeTrash(ids)
      notice = `已彻底删除 ${r.done?.length || 0} 个` + (r.failed?.length ? `，失败 ${r.failed.length} 个` : '')
      await load()
    } catch (e) {
      error = e.message
    }
    busy = ''
  }

  async function doEmpty() {
    if (!items.length) return
    if (!confirm(
      `清空回收站：${items.length} 个文件，共 ${fmtSize(totalSize)}。\n\n` +
      `⚠️ 彻底删除，无法恢复。确认执行？`
    )) return
    busy = 'empty'
    error = ''
    notice = ''
    try {
      const r = await emptyTrash()
      notice = `已清空回收站，释放 ${fmtSize(r.freed_bytes || 0)}`
      await load()
    } catch (e) {
      error = e.message
    }
    busy = ''
  }

  function fmtSize(bytes) {
    if (!bytes) return '0 B'
    const units = ['B', 'KB', 'MB', 'GB', 'TB']
    const i = Math.floor(Math.log(bytes) / Math.log(1024))
    return (bytes / Math.pow(1024, i)).toFixed(i > 0 ? 1 : 0) + ' ' + units[i]
  }

  function fmtTime(ms) {
    if (!ms) return '时间未知'
    const d = new Date(ms)
    const pad = n => String(n).padStart(2, '0')
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`
  }

  function fileExt(p) {
    const i = p.lastIndexOf('.')
    return i > 0 ? p.slice(i + 1).toUpperCase().slice(0, 4) : 'FILE'
  }

  function close(e) {
    if (e && e.target !== e.currentTarget) return
    dispatch('close')
  }
</script>

<div class="overlay" on:click={close} role="presentation">
  <div class="panel" role="dialog" aria-label="回收站">
    <div class="panel-head">
      <div class="title">
        回收站
        {#if items.length}
          <span class="pill">{items.length} 个 · {fmtSize(totalSize)}</span>
        {/if}
      </div>
      <button class="btn btn-ghost btn-sm" on:click={() => dispatch('close')}>关闭</button>
    </div>

    {#if items.length > 0}
      <div class="toolbar">
        <button class="btn btn-ghost btn-sm" on:click={toggleAll}>
          {checkedCount === items.length ? '全不选' : '全选'}
        </button>
        <button class="btn btn-primary btn-sm" on:click={() => doRestore(items.filter(i => checked[i.id]).map(i => i.id))}
          disabled={!checkedCount || !!busy}>
          恢复选中{checkedCount ? `（${checkedCount}）` : ''}
        </button>
        <button class="btn btn-ghost btn-sm" on:click={() => doPurge(items.filter(i => checked[i.id]).map(i => i.id))}
          disabled={!checkedCount || !!busy}>
          彻底删除选中
        </button>
        <span class="spacer"></span>
        <button class="btn btn-danger btn-sm" on:click={doEmpty} disabled={!!busy}>
          {busy === 'empty' ? '清空中…' : '清空回收站'}
        </button>
      </div>
    {/if}

    {#if error}
      <div class="error">{error}</div>
    {/if}
    {#if notice}
      <div class="ok-msg">{notice}</div>
    {/if}

    {#if loading}
      <div class="state"><div class="spinner"></div></div>
    {:else if items.length === 0}
      <div class="state">
        回收站是空的。<br />
        用「删除（进回收站）」清理重复文件后，副本会出现在这里。
      </div>
    {:else}
      <div class="list">
        {#each items as it (it.id)}
          <div class="row" class:on={checked[it.id]}>
            <input type="checkbox" checked={!!checked[it.id]} on:change={() => toggle(it.id)} />
            <span class="ext">{fileExt(it.virtual)}</span>
            <span class="main">
              <span class="path" title={it.virtual}>{it.virtual}</span>
              <span class="meta">{fmtSize(it.size)} · 删除于 {fmtTime(it.deleted_at)} · {it.location}</span>
            </span>
            <span class="ops">
              <button class="btn btn-ghost btn-sm" on:click={() => doRestore([it.id])} disabled={!!busy}>恢复</button>
              <button class="btn btn-ghost btn-sm danger" on:click={() => doPurge([it.id])} disabled={!!busy}>删除</button>
            </span>
          </div>
        {/each}
      </div>
      {#if checkedCount}
        <div class="selbar">已选 {checkedCount} 个，共 {fmtSize(checkedBytes)}</div>
      {/if}
    {/if}
  </div>
</div>

<style>
  .overlay {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.35);
    z-index: 500;
    display: flex;
    align-items: flex-start;
    justify-content: center;
    padding: 48px 16px 16px;
    overflow-y: auto;
  }
  .panel {
    width: min(860px, 100%);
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
    background: var(--surface2);
    color: var(--text2);
  }

  .toolbar {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }
  .spacer { flex: 1; }

  .list {
    display: flex;
    flex-direction: column;
    gap: 2px;
    max-height: 58vh;
    overflow-y: auto;
  }
  .row {
    display: flex;
    align-items: center;
    gap: 10px;
    padding: 7px 8px;
    border-radius: 6px;
    font-size: 0.82rem;
  }
  .row:hover { background: var(--surface2); }
  .row.on { background: rgba(59, 130, 246, 0.08); }
  .ext {
    width: 42px;
    height: 42px;
    flex: 0 0 auto;
    border-radius: 4px;
    background: var(--surface2);
    color: var(--text2);
    font-size: 0.6rem;
    font-weight: 600;
    display: flex;
    align-items: center;
    justify-content: center;
    letter-spacing: 0.02em;
  }
  .main {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }
  .path {
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .meta { font-size: 0.72rem; color: var(--text2); }
  .ops { display: flex; gap: 4px; flex: 0 0 auto; }
  .ops .danger { color: var(--danger); }

  .selbar {
    font-size: 0.78rem;
    color: var(--text2);
    text-align: right;
  }

  .error {
    padding: 10px 12px;
    border-radius: var(--radius);
    background: rgba(239, 68, 68, 0.1);
    color: var(--danger);
    font-size: 0.85rem;
    white-space: pre-wrap;
  }
  .ok-msg {
    padding: 10px 12px;
    border-radius: var(--radius);
    background: rgba(34, 197, 94, 0.1);
    color: var(--success);
    font-size: 0.85rem;
  }
  .state {
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 48px 16px;
    color: var(--text2);
    font-size: 0.9rem;
    text-align: center;
    line-height: 1.7;
  }
</style>
