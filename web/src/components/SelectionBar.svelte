<script>
  import { createEventDispatcher } from 'svelte'

  export let count = 0
  export let allSelected = false

  const dispatch = createEventDispatcher()
</script>

<div class="selection-bar">
  <span class="count">已选 {count} 项</span>
  <div class="actions">
    <button class="btn btn-ghost btn-sm" on:click={() => dispatch('selectall')}>
      {allSelected ? '取消全选' : '全选'}
    </button>
    <button class="btn btn-primary btn-sm" on:click={() => dispatch('move')}>
      <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
        <path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"/>
        <polyline points="9 13 12 10 15 13"/>
      </svg>
      移动到…
    </button>
    <button class="btn btn-ghost btn-sm danger" on:click={() => dispatch('delete')}>删除</button>
    <button class="btn btn-ghost btn-sm" on:click={() => dispatch('clear')}>取消选择</button>
  </div>
</div>

<style>
  .selection-bar {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 6px 16px;
    background: rgba(59, 130, 246, 0.08);
    border-bottom: 1px solid var(--border);
    flex-shrink: 0;
    flex-wrap: wrap;
  }

  .count {
    font-size: 0.85rem;
    font-weight: 600;
    color: var(--primary);
  }

  .actions {
    display: flex;
    align-items: center;
    gap: 4px;
    margin-left: auto;
  }

  .danger { color: var(--danger); }
  .danger:hover { background: rgba(239, 68, 68, 0.1); color: var(--danger); }

  @media (max-width: 640px) {
    .selection-bar { padding: 6px 12px; gap: 6px; }
    .count { font-size: 0.8rem; }
  }
</style>
