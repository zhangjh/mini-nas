<script>
  import { createEventDispatcher, onMount } from 'svelte'
  import { listFiles, moveFiles } from '../lib/api.js'

  // items: 待移动的条目（FileInfo），需要 is_dir/name 判断能否作为目标与展示。
  export let items = []
  // currentPath: 这些条目当前所在目录，用于识别「移到原地」这种空操作。
  export let currentPath = ''

  const dispatch = createEventDispatcher()

  let browse = ''      // 正在浏览的目录，'' 表示挂载点根视图
  let dirs = []
  let loading = true
  let error = ''
  let conflict = 'rename'
  let moving = false

  $: movingDirs = items.filter(i => i.is_dir).map(i => i.path)
  // 根视图（browse === ''）只是挂载点的聚合展示，不是真实目录，不能作为落点；
  // 目标也不能是条目自身或其子目录，否则服务端只能逐个报错，不如提前禁用。
  $: destInvalid = !browse ||
    browse === currentPath ||
    movingDirs.some(d => browse === d || browse.startsWith(d + '/'))

  $: crumbs = (() => {
    const list = [{ name: '根目录', path: '' }]
    let acc = ''
    for (const part of browse ? browse.split('/') : []) {
      acc = acc ? `${acc}/${part}` : part
      list.push({ name: part, path: acc })
    }
    return list
  })()

  onMount(() => load(''))

  async function load(dir) {
    loading = true
    error = ''
    try {
      const data = await listFiles(dir, { sortBy: 'name' })
      // 只列目录；正在被移动的目录也要排除，否则用户可以把自己搬进自己。
      dirs = (data.items || []).filter(i => i.is_dir && !movingDirs.includes(i.path))
      browse = data.path ?? dir
    } catch (e) {
      error = e.message
      dirs = []
    }
    loading = false
  }

  async function confirmMove() {
    if (destInvalid || moving) return
    moving = true
    error = ''
    try {
      const report = await moveFiles(items.map(i => i.path), browse, conflict)
      dispatch('moved', report)
    } catch (e) {
      error = e.message
      moving = false
    }
  }

  function close() {
    if (!moving) dispatch('close')
  }
</script>

<div class="overlay" on:click|self={close}>
  <div class="dialog">
    <div class="dialog-header">
      <h3>移动到</h3>
      <button class="btn btn-ghost btn-sm" on:click={close} disabled={moving}>
        <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><line x1="18" y1="6" x2="6" y2="18"/><line x1="6" y1="6" x2="18" y2="18"/></svg>
      </button>
    </div>

    <div class="summary">
      共 {items.length} 项：{items.slice(0, 3).map(i => i.name).join('、')}{items.length > 3 ? ` 等 ${items.length} 项` : ''}
    </div>

    <div class="crumbs">
      {#each crumbs as crumb, i}
        {#if i > 0}<span class="sep">/</span>{/if}
        <button class="crumb" class:active={i === crumbs.length - 1} on:click={() => load(crumb.path)}>
          {crumb.name}
        </button>
      {/each}
    </div>

    <div class="dir-list">
      {#if loading}
        <div class="state"><div class="spinner"></div></div>
      {:else if error}
        <div class="state error">{error}</div>
      {:else if dirs.length === 0}
        <div class="state muted">{browse ? '此目录下没有子目录' : '没有可用的挂载点'}</div>
      {:else}
        {#each dirs as dir}
          <button class="dir-row" on:click={() => load(dir.path)}>
            <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="#eab308" stroke-width="2">
              <path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"/>
            </svg>
            <span class="dir-name">{dir.name}</span>
          </button>
        {/each}
      {/if}
    </div>

    <div class="footer">
      <div class="dest-line">
        <span class="label">目标目录</span>
        <span class="value">{browse || '根目录'}</span>
      </div>
      {#if destInvalid}
        <div class="warn">
          {#if !browse}
            根目录不是真实目录，请进入一个挂载目录
          {:else if browse === currentPath}
            这就是文件当前所在目录，请选择其他目录
          {:else}
            不能移动到待移动目录的内部
          {/if}
        </div>
      {/if}
      <div class="conflict-line">
        <span class="label">同名文件</span>
        <select bind:value={conflict} disabled={moving}>
          <option value="rename">自动重命名（保留两者）</option>
          <option value="skip">跳过</option>
          <option value="overwrite">覆盖目标</option>
        </select>
      </div>
      <div class="actions">
        <button class="btn btn-ghost" on:click={close} disabled={moving}>取消</button>
        <button class="btn btn-primary" on:click={confirmMove} disabled={destInvalid || moving}>
          {moving ? '移动中...' : `移动 ${items.length} 项`}
        </button>
      </div>
    </div>
  </div>
</div>

<style>
  .overlay {
    position: fixed;
    inset: 0;
    background: rgba(0,0,0,0.4);
    z-index: 100;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 16px;
  }

  .dialog {
    background: var(--surface);
    border-radius: 12px;
    width: 100%;
    max-width: 520px;
    max-height: 82vh;
    display: flex;
    flex-direction: column;
    box-shadow: var(--shadow-lg);
  }

  .dialog-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 14px 20px;
    border-bottom: 1px solid var(--border);
  }
  .dialog-header h3 { font-size: 1.05rem; }

  .summary {
    padding: 10px 20px 0;
    font-size: 0.8rem;
    color: var(--text2);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .crumbs {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 2px;
    padding: 8px 16px;
    font-size: 0.8rem;
  }
  .crumb {
    padding: 2px 6px;
    border-radius: 4px;
    color: var(--text2);
    max-width: 140px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .crumb:hover { background: var(--surface2); color: var(--text); }
  .crumb.active { color: var(--primary); font-weight: 600; }
  .sep { color: var(--border); }

  .dir-list {
    flex: 1;
    min-height: 180px;
    max-height: 320px;
    overflow-y: auto;
    border-top: 1px solid var(--border);
    border-bottom: 1px solid var(--border);
    padding: 4px 8px;
  }

  .dir-row {
    display: flex;
    align-items: center;
    gap: 8px;
    width: 100%;
    padding: 9px 12px;
    border-radius: 6px;
    font-size: 0.9rem;
    color: var(--text);
    text-align: left;
  }
  .dir-row:hover { background: var(--surface2); }
  .dir-name { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

  .state {
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 40px 16px;
    font-size: 0.85rem;
    color: var(--text2);
  }
  .state.error { color: var(--danger); }

  .footer {
    padding: 12px 20px 16px;
    display: flex;
    flex-direction: column;
    gap: 8px;
  }

  .dest-line, .conflict-line {
    display: flex;
    align-items: center;
    gap: 8px;
    font-size: 0.82rem;
  }
  .label { color: var(--text2); flex-shrink: 0; }
  .value {
    font-family: 'SF Mono', 'Fira Code', monospace;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .conflict-line select {
    padding: 4px 8px;
    border: 1px solid var(--border);
    border-radius: 6px;
    background: var(--surface);
    font-size: 0.82rem;
  }

  .warn {
    font-size: 0.78rem;
    color: var(--danger);
  }

  .actions {
    display: flex;
    gap: 8px;
    justify-content: flex-end;
    margin-top: 4px;
  }

  @media (max-width: 640px) {
    .dialog { max-height: 90vh; }
    .dir-list { max-height: none; }
  }
</style>
