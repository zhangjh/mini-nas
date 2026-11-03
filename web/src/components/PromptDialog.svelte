<script>
  import { createEventDispatcher, onMount } from 'svelte'

  export let title = ''
  export let message = ''
  export let value = ''
  export let placeholder = ''
  export let confirmText = '确定'
  export let danger = false
  // 为 true 时显示输入框（重命名）；为 false 时只做确认（删除）。
  export let withInput = false

  const dispatch = createEventDispatcher()
  let text = value
  let inputEl

  onMount(() => {
    if (withInput && inputEl) {
      inputEl.focus()
      inputEl.select()
    }
  })

  function cancel() {
    dispatch('cancel')
  }

  function confirm() {
    if (withInput && !text.trim()) return
    dispatch('confirm', withInput ? text.trim() : undefined)
  }

  function handleKeydown(e) {
    if (e.key === 'Escape') cancel()
    else if (e.key === 'Enter' && withInput) confirm()
  }
</script>

<svelte:window on:keydown={handleKeydown} />

<div class="modal-overlay" role="presentation" on:click|self={cancel}>
  <div class="modal" role="dialog" aria-modal="true" aria-label={title}>
    <h3>{title}</h3>
    {#if message}
      <p class="prompt-message">{message}</p>
    {/if}
    {#if withInput}
      <input
        class="prompt-input"
        type="text"
        bind:this={inputEl}
        bind:value={text}
        placeholder={placeholder || title}
        aria-label={placeholder || title}
      />
    {/if}
    <div class="modal-actions">
      <button class="btn btn-ghost" on:click={cancel}>取消</button>
      <button
        class="btn {danger ? 'btn-danger' : 'btn-primary'}"
        on:click={confirm}
        disabled={withInput && !text.trim()}
      >
        {confirmText}
      </button>
    </div>
  </div>
</div>

<style>
  .prompt-message {
    color: var(--text2);
    font-size: 0.9rem;
    line-height: 1.6;
    margin-bottom: 4px;
    word-break: break-all;
  }

  .prompt-input {
    margin-top: 8px;
  }
</style>
