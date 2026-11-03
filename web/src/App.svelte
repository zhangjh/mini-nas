<script>
  import { onMount } from 'svelte'
  import { isAuthenticated, notification, currentPath, files, totalFiles, isLoading,
    sortBy, sortDesc, viewMode, selectedFiles, showUpload, showNewFolder,
    previewFile, searchQuery, searchResults, showSettings, notify } from './lib/stores.js'
  import { setToken, getToken, listFiles, login as apiLogin,
    register as apiRegister, mkdir, deleteFile, deleteFiles, renameFile, uploadFile, downloadFile,
    moveFiles, searchFiles, healthCheck, setOnAuthError, listMounts } from './lib/api.js'
  import LoginForm from './components/LoginForm.svelte'
  import Breadcrumb from './components/Breadcrumb.svelte'
  import FileList from './components/FileList.svelte'
  import FileGrid from './components/FileGrid.svelte'
  import FilePreview from './components/FilePreview.svelte'
  import UploadDialog from './components/UploadDialog.svelte'
  import StorageSettings from './components/StorageSettings.svelte'
  import SemanticSearch from './components/SemanticSearch.svelte'
  import DedupPanel from './components/DedupPanel.svelte'
  import SelectionBar from './components/SelectionBar.svelte'
  import MoveDialog from './components/MoveDialog.svelte'
  import PromptDialog from './components/PromptDialog.svelte'
  import Onboarding from './components/Onboarding.svelte'

  let authed = false
  let loading = true
  let searchActive = false
  let searching = false
  // 全局搜索在途标记：连续输入时只采纳最后一次查询的结果。
  let searchToken = 0
  let searchTimer
  let history = []
  let historyIdx = -1
  // 语义检索面板：seed 非空表示以图搜图（来自文件网格的「找相似图片」）。
  let showSemantic = false
  let semanticSeed = ''
  let showDedup = false
  // 移动对话框：moveTargets 为待移动条目，空数组表示未打开。
  let moveTargets = []
  // 重命名/删除改用应用内弹窗，避免系统的 prompt/confirm。
  let renameTarget = null
  let renameValue = ''
  let deleteRequest = null
  // 挂载点数量：null 表示尚未获取成功，避免网络异常时误判为「没有挂载点」。
  let mountsCount = null
  let onboardingDismissed = false
  $: showOnboarding = mountsCount === 0 && !onboardingDismissed

  // 目录列表滚动分页：每次 200 条，接近底部时追加下一页。
  const PAGE_SIZE = 200
  let page = 0          // 当前已加载到第几页
  let hasMore = false
  let loadingMore = false
  // 目录/排序切换后，丢弃仍在途的旧分页响应，避免把上一个目录的数据追加进来。
  let loadToken = 0

  isAuthenticated.subscribe(v => authed = v)

  onMount(async () => {
    setOnAuthError(() => {
      isAuthenticated.set(false)
      files.set([])
      currentPath.set('')
    })
    if (getToken()) {
      try {
        await healthCheck()
        isAuthenticated.set(true)
        // 先拿到挂载点数量再结束 loading，避免「空目录」闪一下才切到引导页。
        await Promise.all([refreshMounts(), loadDir('')])
        history = ['']
        historyIdx = 0
      } catch {
        setToken(null)
        isAuthenticated.set(false)
      }
    }
    loading = false
  })

  async function loadDir(dir) {
    if (dir === undefined) dir = $currentPath
    const token = ++loadToken
    $isLoading = true
    $selectedFiles = new Set()
    page = 0
    hasMore = false
    try {
      const data = await listFiles(dir, {
        sortBy: $sortBy,
        sortDesc: $sortDesc,
        page: 1,
        pageSize: PAGE_SIZE
      })
      if (token !== loadToken) return
      const items = data.items || []
      files.set(items)
      totalFiles.set(data.total || 0)
      currentPath.set(data.path || dir)
      page = 1
      hasMore = items.length < (data.total || 0)
    } catch (e) {
      if (token === loadToken) notify(e.message, 'error')
    } finally {
      if (token === loadToken) $isLoading = false
    }
  }

  // 滑到接近底部时追加下一页。分页期间滚动事件会连续触发，用 loadingMore 去重。
  async function loadMore() {
    if ($isLoading || loadingMore || !hasMore || searchActive) return
    const token = loadToken
    const nextPage = page + 1
    loadingMore = true
    try {
      const data = await listFiles($currentPath, {
        sortBy: $sortBy,
        sortDesc: $sortDesc,
        page: nextPage,
        pageSize: PAGE_SIZE
      })
      if (token !== loadToken) return
      const items = data.items || []
      const loadedBefore = $files.length
      files.update(list => [...list, ...items])
      totalFiles.set(data.total || 0)
      page = nextPage
      hasMore = loadedBefore + items.length < (data.total || 0)
    } catch (e) {
      if (token === loadToken) notify(e.message, 'error')
    } finally {
      loadingMore = false
    }
  }

  function handleContentScroll(e) {
    if ($isLoading || searchActive) return
    const el = e.currentTarget
    // 提前 400px 预加载，滚到底时下一页通常已经就绪。
    if (el.scrollHeight - el.scrollTop - el.clientHeight < 400) {
      loadMore()
    }
  }

  // 删除后不改整页 loading，只静默重拉「已经加载过的那几页」：
  // 这样后面的条目会补上来，已加载窗口保持连续，滚动位置也不会被清空。
  async function refreshLoadedPages() {
    if (searchActive || page < 1) return
    const token = ++loadToken
    const pagesLoaded = page
    try {
      const results = await Promise.all(
        Array.from({ length: pagesLoaded }, (_, i) =>
          listFiles($currentPath, {
            sortBy: $sortBy,
            sortDesc: $sortDesc,
            page: i + 1,
            pageSize: PAGE_SIZE
          }))
      )
      if (token !== loadToken) return
      const items = results.flatMap(d => d.items || [])
      const total = results[0]?.total || 0
      files.set(items)
      totalFiles.set(total)
      page = pagesLoaded
      hasMore = items.length < total
    } catch (e) {
      if (token === loadToken) notify(e.message, 'error')
    }
  }

  async function handleLogin(username, password) {
    try {
      const data = await apiLogin(username, password)
      setToken(data.token)
      isAuthenticated.set(true)
      notify('登录成功', 'success')
      loadDir('')
      history = ['']
      historyIdx = 0
    } catch (e) {
      throw e
    }
  }

  async function handleRegister(username, password) {
    try {
      const data = await apiRegister(username, password)
      setToken(data.token)
      isAuthenticated.set(true)
      notify('注册成功', 'success')
      loadDir('')
      history = ['']
      historyIdx = 0
    } catch (e) {
      throw e
    }
  }

  function handleLogout() {
    setToken(null)
    isAuthenticated.set(false)
    files.set([])
    currentPath.set('')
  }

  function handleNavigate(path) {
    // 从搜索结果点击目录时，必须先退出搜索态：否则主区域仍命中
    // `searchActive && $searchQuery` 分支，继续渲染搜索结果页，看起来像没反应。
    searchQuery.set('')
    searchToken++
    searching = false
    searchResults.set([])
    searchActive = false
    currentPath.set(path)
    loadDir(path)
    history = history.slice(0, historyIdx + 1)
    history.push(path)
    historyIdx = history.length - 1
  }

  function goBack() {
    if (historyIdx <= 0) return
    historyIdx--
    const path = history[historyIdx]
    currentPath.set(path)
    loadDir(path)
  }

  function handleSort(by) {
    if ($sortBy === by) {
      sortDesc.update(v => !v)
    } else {
      sortBy.set(by)
      sortDesc.set(false)
    }
    loadDir()
  }

  async function handleNewFolder(name) {
    // 根视图是挂载点列表，不是真实目录，服务端没有可建的落点。
    if (!$currentPath) {
      notify('请先进入一个挂载目录', 'error')
      return
    }
    if (!name) return
    try {
      const path = `${$currentPath}/${name}`
      await mkdir(path)
      notify('目录已创建', 'success')
      loadDir()
    } catch (e) {
      notify(e.message, 'error')
    }
  }

  // 删除成功后只把对应条目从当前视图剔除，不再整页重新拉目录：
  // loadDir() 会置 isLoading=true，让整个文件列表闪一下 loading。
  // 返回实际从当前目录移除的条数，用来同步顶部的项目计数。
  function removeFromView(paths) {
    const doomed = new Set(paths)
    let removedFromDir = 0
    files.update(list => {
      const rest = list.filter(f => !doomed.has(f.path))
      removedFromDir = list.length - rest.length
      return rest
    })
    searchResults.update(list => list.filter(f => !doomed.has(f.path)))
    if (removedFromDir) {
      totalFiles.update(n => Math.max(0, n - removedFromDir))
    }
    $selectedFiles = new Set([...$selectedFiles].filter(p => !doomed.has(p)))
    if ($previewFile && doomed.has($previewFile.path)) {
      $previewFile = null
    }
  }

  // 删除的确认集中在这里：列表行按钮、右键菜单、预览面板都会走到同一个入口。
  // 先记录待删路径并弹出应用内确认框，真正删除在 confirmDeleteRequest 里执行。
  function handleDelete(path) {
    const item = [...$files, ...$searchResults].find(f => f.path === path)
    const name = path.split('/').pop()
    deleteRequest = {
      paths: [path],
      message: item?.is_dir
        ? `确认删除目录「${name}」？其中的所有内容都会被一并删除，且不可恢复。`
        : `确认删除「${name}」？此操作不可恢复。`
    }
  }

  async function performDelete(path) {
    try {
      await deleteFile(path)
      notify('已删除', 'success')
      removeFromView([path])
      // 局部刷新：静默重拉已加载的页，后一条目补位，不出现整页 loading。
      refreshLoadedPages()
    } catch (e) {
      notify(e.message, 'error')
    }
  }

  function openRename(path) {
    renameTarget = path
    renameValue = path.split('/').pop()
  }

  function confirmRename(newName) {
    const path = renameTarget
    renameTarget = null
    if (!path || !newName) return
    handleRename(path, newName)
  }

  function confirmDeleteRequest() {
    const req = deleteRequest
    deleteRequest = null
    if (!req) return
    if (req.paths.length === 1) performDelete(req.paths[0])
    else performBatchDelete(req.paths)
  }

  async function handleRename(path, newName) {
    try {
      await renameFile(path, newName)
      notify('已重命名', 'success')
      loadDir()
    } catch (e) {
      notify(e.message, 'error')
    }
  }

  async function handleUpload(path, file) {
    try {
      await uploadFile(path, file)
      notify('上传成功', 'success')
      loadDir()
    } catch (e) {
      notify(e.message, 'error')
    }
  }

  function handlePreview(file) {
    $previewFile = file
  }

  function handleSearch(q) {
    if (!q.trim()) {
      clearTimeout(searchTimer)
      searchToken++
      searching = false
      searchActive = false
      searchResults.set([])
      return
    }
    searchActive = true
    // 搜索结果视图不提供多选；不清空的话批量操作会指向当前不可见的条目。
    $selectedFiles = new Set()
    clearTimeout(searchTimer)
    const token = ++searchToken
    searching = true
    searchTimer = setTimeout(async () => {
      try {
        // 全局搜索：不传当前路径，服务端遍历所有挂载点。
        const results = await searchFiles(q)
        if (token !== searchToken) return
        searchResults.set(results || [])
      } catch {
        if (token !== searchToken) return
        searchResults.set([])
      } finally {
        if (token === searchToken) searching = false
      }
    }, 300)
  }

  function handleSelect(item) {
    $selectedFiles = (() => {
      const s = new Set($selectedFiles)
      if (s.has(item.path)) s.delete(item.path)
      else s.add(item.path)
      return s
    })()
  }

  async function refreshMounts() {
    try {
      const list = await listMounts()
      mountsCount = (list || []).length
    } catch {
      mountsCount = null
    }
  }

  function handleMountsChanged() {
    refreshMounts()
    loadDir()
  }

  function openSemantic(seed = '') {
    semanticSeed = seed
    showSemantic = true
  }

  function handleSelectAll() {
    $selectedFiles = (() => {
      const s = new Set($selectedFiles)
      const all = $files.map(f => f.path)
      const allSelected = all.every(p => s.has(p))
      if (allSelected) return new Set()
      return new Set(all)
    })()
  }

  // 当前视图下被选中的完整条目（需要 is_dir/name，不能只用路径集合）。
  function selectedItems() {
    const source = searchActive ? $searchResults : $files
    return source.filter(f => $selectedFiles.has(f.path))
  }

  function openMove(items) {
    if (!items.length) return
    moveTargets = items
  }

  // 批量搬运是「部分成功」语义，结果必须逐项汇报，不能只说「成功」或「失败」。
  async function handleMoved(event) {
    const report = event.detail || {}
    moveTargets = []
    $selectedFiles = new Set()

    const { moved = 0, skipped = 0, failed = 0, items = [] } = report
    if (failed > 0) {
      const first = items.find(i => i.status === 'failed')
      notify(`移动完成：成功 ${moved} 项，跳过 ${skipped} 项，失败 ${failed} 项${first ? `（${first.reason}）` : ''}`, 'error')
    } else if (moved === 0) {
      notify(`未移动任何文件：${skipped} 项已跳过`, 'info')
    } else {
      notify(`已移动 ${moved} 项${skipped ? `，跳过 ${skipped} 项` : ''}`, 'success')
    }
    loadDir()
  }

  // 批量删除：先弹应用内确认框，确认后走服务端单次请求，逐项结果汇总后一次性提示。
  function handleBatchDelete() {
    const items = selectedItems()
    if (!items.length) return
    deleteRequest = {
      paths: items.map(i => i.path),
      message: `确认删除选中的 ${items.length} 项？目录会连同内容一并删除，且不可恢复。`
    }
  }

  async function performBatchDelete(paths) {
    try {
      const report = await deleteFiles(paths)
      const { deleted = 0, skipped = 0, failed = 0, items: results = [] } = report || {}
      if (failed > 0) {
        const first = results.find(i => i.status === 'failed')
        notify(`删除完成：成功 ${deleted} 项，跳过 ${skipped} 项，失败 ${failed} 项${first ? `（${first.reason}）` : ''}`, 'error')
      } else {
        notify(`已删除 ${deleted} 项${skipped ? `，${skipped} 项已不存在` : ''}`, 'success')
      }
      $selectedFiles = new Set()
      // deleted=成功删除，skipped=路径本来就不存在（视同已消失），两者都从视图里去掉；
      // failed 保留在列表里，用户能看到并重试。
      const gone = results
        .filter(i => i.status === 'deleted' || i.status === 'skipped')
        .map(i => i.source)
      removeFromView(gone)
      refreshLoadedPages()
    } catch (e) {
      notify(e.message, 'error')
    }
  }

  // 复选框的半选态只能通过 DOM 属性设置，Svelte 没有对应的绑定语法。
  function indeterminate(node, value) {
    node.indeterminate = value
    return { update: v => { node.indeterminate = v } }
  }

  $: allSelected = $files.length > 0 && $files.every(f => $selectedFiles.has(f.path))
  $: partlySelected = $selectedFiles.size > 0 && !allSelected
</script>

{#if loading}
  <div class="loading-screen">
    <div class="spinner"></div>
  </div>
{:else if !authed}
  <LoginForm onLogin={handleLogin} onRegister={handleRegister} />
{:else}
  <div class="app">
    <header class="header">
      <div class="header-inner">
      <div class="header-left">
        <img src="/logo.png" alt="Mini-NAS" class="logo-img" />
      </div>
      {#if !showOnboarding}
      <div class="header-center">
        <div class="search-bar">
          <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="11" cy="11" r="8"/><path d="m21 21-4.35-4.35"/></svg>
          <input
            type="text"
            placeholder="搜索全部文件..."
            bind:value={$searchQuery}
            on:input={() => handleSearch($searchQuery)}
            on:blur={() => setTimeout(() => { if (!$searchQuery) searchActive = false }, 200)}
          />
          {#if searching}
            <div class="spinner search-spinner" aria-label="搜索中"></div>
          {/if}
        </div>
      </div>
      {/if}
      <div class="header-right">
        {#if !showOnboarding}
        <button
          class="btn btn-ghost btn-sm"
          on:click={() => $showUpload = true}
          disabled={!$currentPath}
          title={$currentPath ? '上传文件' : '请先进入一个挂载目录'}
        >
          <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="17 8 12 3 7 8"/><line x1="12" y1="3" x2="12" y2="15"/></svg>
          <span class="btn-text">上传</span>
        </button>
        <button
          class="btn btn-ghost btn-sm"
          on:click={() => openSemantic()}
          title="用中文描述找图片"
        >
          <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M12 3v3"/><path d="M12 18v3"/><path d="M3 12h3"/><path d="M18 12h3"/><circle cx="12" cy="12" r="4"/></svg>
          <span class="btn-text">智能检索</span>
        </button>
        <button
          class="btn btn-ghost btn-sm"
          on:click={() => (showDedup = true)}
          title="扫描并清理内容重复的文件"
        >
          <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><rect x="9" y="9" width="12" height="12" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg>
          <span class="btn-text">重复文件</span>
        </button>
        {/if}
        <button class="btn btn-ghost btn-sm" on:click={() => $showSettings = true}>
          <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 0 1 0 2.83 2 2 0 0 1-2.83 0l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 0 1-2 2 2 2 0 0 1-2-2v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 0 1-2.83 0 2 2 0 0 1 0-2.83l.06-.06A1.65 1.65 0 0 0 4.68 15a1.65 1.65 0 0 0-1.51-1H3a2 2 0 0 1-2-2 2 2 0 0 1 2-2h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 0 1 0-2.83 2 2 0 0 1 2.83 0l.06.06A1.65 1.65 0 0 0 9 4.68a1.65 1.65 0 0 0 1-1.51V3a2 2 0 0 1 2-2 2 2 0 0 1 2 2v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 0 1 2.83 0 2 2 0 0 1 0 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 0 1 2 2 2 2 0 0 1-2 2h-.09a1.65 1.65 0 0 0-1.51 1z"/></svg>
          <span class="btn-text">存储</span>
        </button>
        <button class="btn btn-ghost btn-sm" on:click={handleLogout}><span class="btn-text">退出</span></button>
      </div>
      </div>
    </header>

    {#if showOnboarding}
      <Onboarding
        on:addmount={() => $showSettings = true}
        on:skip={() => onboardingDismissed = true}
      />
    {:else}
    <div class="toolbar">
      <div class="toolbar-inner">
      <div class="toolbar-left">
        <button class="btn btn-ghost btn-sm" on:click={goBack} disabled={historyIdx <= 0} title="返回上一页">
          <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="15 18 9 12 15 6"/></svg>
        </button>
        <Breadcrumb currentPath={$currentPath} on:navigate={e => handleNavigate(e.detail)} />
      </div>
      <div class="toolbar-actions">
        <button
          class="btn btn-ghost btn-sm"
          on:click={() => handleNewFolder(prompt('文件夹名称：') || '')}
          disabled={!$currentPath}
          title={$currentPath ? '新建文件夹' : '根目录由挂载点构成，请先进入一个挂载目录'}
        >
          <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"/><line x1="12" y1="11" x2="12" y2="17"/><line x1="9" y1="14" x2="15" y2="14"/></svg>
          新建文件夹
        </button>
        <div class="view-toggle">
          <button class="btn btn-ghost btn-sm" class:active={$viewMode === 'list'} on:click={() => viewMode.set('list')} title="列表视图">
            <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><line x1="8" y1="6" x2="21" y2="6"/><line x1="8" y1="12" x2="21" y2="12"/><line x1="8" y1="18" x2="21" y2="18"/><line x1="3" y1="6" x2="3.01" y2="6"/><line x1="3" y1="12" x2="3.01" y2="12"/><line x1="3" y1="18" x2="3.01" y2="18"/></svg>
          </button>
          <button class="btn btn-ghost btn-sm" class:active={$viewMode === 'grid'} on:click={() => viewMode.set('grid')} title="网格视图">
            <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><rect x="3" y="3" width="7" height="7"/><rect x="14" y="3" width="7" height="7"/><rect x="3" y="14" width="7" height="7"/><rect x="14" y="14" width="7" height="7"/></svg>
          </button>
        </div>
      </div>
      </div>
    </div>

    {#if $selectedFiles.size > 0}
      <SelectionBar
        count={$selectedFiles.size}
        {allSelected}
        on:selectall={handleSelectAll}
        on:move={() => openMove(selectedItems())}
        on:delete={handleBatchDelete}
        on:clear={() => $selectedFiles = new Set()}
      />
    {/if}

    <main class="content" on:scroll={handleContentScroll}>
      <div class="sort-bar">
        <div class="sort-inner">
          <label class="select-all" title="全选 / 取消全选">
            <input
              type="checkbox"
              checked={allSelected}
              use:indeterminate={partlySelected}
              on:change={handleSelectAll}
              disabled={$files.length === 0}
            />
          </label>
          <button class="sort-btn sort-name" class:active={$sortBy === 'name'} on:click={() => handleSort('name')}>
            名称 {$sortBy === 'name' ? ($sortDesc ? '↑' : '↓') : ''}
          </button>
          <button class="sort-btn sort-size" class:active={$sortBy === 'size'} on:click={() => handleSort('size')}>
            大小 {$sortBy === 'size' ? ($sortDesc ? '↑' : '↓') : ''}
          </button>
          <button class="sort-btn sort-time" class:active={$sortBy === 'time'} on:click={() => handleSort('time')}>
            修改时间 {$sortBy === 'time' ? ($sortDesc ? '↑' : '↓') : ''}
          </button>
          <span class="file-count">{$totalFiles} 个项目</span>
        </div>
      </div>

      {#if $isLoading}
        <div class="loading"><div class="spinner"></div></div>
      {:else if searchActive && $searchQuery}
        <div class="search-results">
          <div class="search-header">
            <span>
              搜索结果: "{$searchQuery}"
              {#if searching}<span class="searching-hint">搜索中…</span>{/if}
            </span>
            <button class="btn btn-ghost btn-sm" on:click={() => { clearTimeout(searchTimer); searchToken++; searching = false; searchQuery.set(''); searchActive = false; searchResults.set([]) }}>清除</button>
          </div>
          <FileGrid
            files={$searchResults}
            on:navigate={e => handleNavigate(e.detail)}
            on:preview={e => handlePreview(e.detail)}
            on:download={e => downloadFile(e.detail)}
            on:delete={e => handleDelete(e.detail)}
            on:similar={e => openSemantic(e.detail)}
            on:move={e => openMove([e.detail])}
            on:rename={e => openRename(e.detail)}
          />
          {#if $searchResults.length === 0}
            <div class="empty-state"><p>没有找到匹配的文件</p></div>
          {/if}
        </div>
      {:else if $files.length === 0}
        <div class="empty-state">
          <svg width="48" height="48" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" style="color: var(--text2);">
            <path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"/>
          </svg>
          {#if mountsCount === 0}
            <p>还没有挂载点，添加一个目录后即可开始使用</p>
            <button class="btn btn-primary btn-sm" on:click={() => $showSettings = true}>添加挂载点</button>
          {:else}
            <p>此目录为空</p>
            <button class="btn btn-primary btn-sm" on:click={() => $showUpload = true}>上传文件</button>
          {/if}
        </div>
      {:else if $viewMode === 'grid'}
        <FileGrid
          files={$files}
          selected={$selectedFiles}
          on:navigate={e => handleNavigate(e.detail)}
          on:preview={e => handlePreview(e.detail)}
          on:download={e => downloadFile(e.detail)}
          on:delete={e => handleDelete(e.detail)}
          on:similar={e => openSemantic(e.detail)}
          on:select={e => handleSelect(e.detail)}
          on:move={e => openMove([e.detail])}
          on:rename={e => openRename(e.detail)}
        />
      {:else}
        <FileList
          files={$files}
          selected={$selectedFiles}
          on:navigate={e => handleNavigate(e.detail)}
          on:preview={e => handlePreview(e.detail)}
          on:download={e => downloadFile(e.detail)}
          on:delete={e => handleDelete(e.detail)}
          on:similar={e => openSemantic(e.detail)}
          on:rename={e => openRename(e.detail)}
          on:move={e => openMove([e.detail])}
          on:select={e => handleSelect(e.detail)}
          on:selectall={handleSelectAll}
        />
      {/if}
      {#if loadingMore}
        <div class="load-more"><div class="spinner"></div></div>
      {/if}
    </main>
    {/if}
  </div>

  {#if $previewFile}
    <FilePreview
      file={$previewFile}
      files={searchActive ? $searchResults : $files}
      hasMore={!searchActive && hasMore}
      on:close={() => $previewFile = null}
      on:navigate={e => $previewFile = e.detail}
      on:needmore={() => { if (!searchActive) loadMore() }}
    />
  {/if}

  {#if $showUpload}
    <UploadDialog
      currentPath={$currentPath}
      on:close={() => $showUpload = false}
      on:upload={e => handleUpload(e.detail.path, e.detail.file)}
    />
  {/if}

  {#if $showSettings}
    <StorageSettings on:changed={handleMountsChanged} on:close={() => $showSettings = false} />
  {/if}

  {#if showSemantic}
    <SemanticSearch
      seed={semanticSeed}
      on:close={() => { showSemantic = false; semanticSeed = '' }}
      on:preview={e => { showSemantic = false; semanticSeed = ''; handlePreview(e.detail) }}
    />
  {/if}

  {#if showDedup}
    <DedupPanel
      on:close={() => { showDedup = false; loadDir() }}
    />
  {/if}

  {#if moveTargets.length > 0}
    <MoveDialog
      items={moveTargets}
      currentPath={$currentPath}
      on:close={() => moveTargets = []}
      on:moved={handleMoved}
    />
  {/if}

  {#if renameTarget}
    <PromptDialog
      title="重命名"
      value={renameValue}
      placeholder="输入新名称"
      confirmText="重命名"
      withInput
      on:confirm={e => confirmRename(e.detail)}
      on:cancel={() => renameTarget = null}
    />
  {/if}

  {#if deleteRequest}
    <PromptDialog
      title="删除确认"
      message={deleteRequest.message}
      confirmText="删除"
      danger
      on:confirm={confirmDeleteRequest}
      on:cancel={() => deleteRequest = null}
    />
  {/if}
{/if}

{#if $notification}
  <div class="notification {$notification.type}" on:click={() => notification.set(null)}>
    {$notification.msg}
  </div>
{/if}

<style>
  .loading-screen {
    display: flex;
    align-items: center;
    justify-content: center;
    height: 100vh;
  }

  .app {
    display: flex;
    flex-direction: column;
    height: 100vh;
  }

  .header {
    background: var(--surface);
    border-bottom: 1px solid var(--border);
    flex-shrink: 0;
    height: var(--header-h);
  }

  .header-inner {
    display: flex;
    align-items: center;
    gap: 16px;
    width: 100%;
    max-width: var(--page-max);
    height: 100%;
    margin: 0 auto;
    padding: 0 var(--page-pad);
  }

  .logo-img {
    height: 28px;
    width: 28px;
    max-height: 28px;
    max-width: 28px;
    object-fit: contain;
    border-radius: 6px;
    display: block;
  }

  .header-center {
    flex: 1;
    min-width: 0;
    max-width: 400px;
  }

  .search-bar {
    display: flex;
    align-items: center;
    gap: 8px;
    background: var(--surface2);
    border-radius: 24px;
    padding: 6px 14px;
    border: 1px solid transparent;
    transition: border-color 0.15s;
  }
  .search-bar:focus-within {
    border-color: var(--primary);
    background: var(--surface);
  }
  .search-bar input {
    border: none;
    background: none;
    padding: 0;
    width: 100%;
    outline: none;
  }
  .search-bar svg {
    color: var(--text2);
    flex-shrink: 0;
  }

  .search-bar .search-spinner {
    width: 14px;
    height: 14px;
    border-width: 2px;
    flex-shrink: 0;
  }

  .searching-hint {
    color: var(--text2);
    font-size: 0.8rem;
    margin-left: 8px;
  }

  .header-right {
    display: flex;
    gap: 8px;
    align-items: center;
    margin-left: auto;
  }

  .toolbar {
    background: var(--surface);
    border-bottom: 1px solid var(--border);
    flex-shrink: 0;
  }

  .toolbar-inner {
    display: flex;
    align-items: center;
    padding: 8px var(--page-pad);
    gap: 8px;
    flex-wrap: wrap;
    width: 100%;
    max-width: var(--page-max);
    margin: 0 auto;
  }
  .toolbar-left {
    display: flex;
    align-items: center;
    gap: 4px;
    flex: 1;
    min-width: 0;
  }

  .toolbar-actions {
    display: flex;
    align-items: center;
    gap: 4px;
  }

  .view-toggle {
    display: flex;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    overflow: hidden;
  }
  .view-toggle .btn {
    border-radius: 0;
  }
  .view-toggle .active {
    background: var(--primary);
    color: white;
  }

  .sort-bar {
    position: sticky;
    top: 0;
    z-index: 5;
    background: var(--surface2);
    border-bottom: 1px solid var(--border);
    font-size: 0.8rem;
    flex-shrink: 0;
  }

  .sort-inner {
    display: grid;
    grid-template-columns: var(--list-cols);
    column-gap: var(--col-gap);
    align-items: center;
    width: 100%;
    max-width: var(--page-max);
    margin: 0 auto;
    padding: 4px var(--page-pad);
  }

  .sort-btn {
    padding: 4px 6px;
    border-radius: 4px;
    color: var(--text2);
    font-size: 0.8rem;
    cursor: pointer;
    background: none;
    border: none;
    transition: all 0.1s;
    justify-self: start;
  }
  .sort-btn:hover { color: var(--text); background: rgba(0,0,0,0.05); }
  .sort-btn.active { color: var(--primary); font-weight: 600; }
  /* 与数据行共用同一组列宽：名称左对齐、大小右对齐、时间左对齐。 */
  .sort-name { grid-column: 3; padding-left: 0; }
  .sort-size { grid-column: 4; justify-self: end; padding-right: 0; }
  .sort-time { grid-column: 5; padding-left: 0; }

  .select-all {
    display: flex;
    align-items: center;
    grid-column: 1;
    padding: 0;
  }
  .select-all input {
    width: 15px;
    height: 15px;
    margin: 0;
    cursor: pointer;
  }
  .select-all input:disabled { cursor: default; opacity: 0.4; }

  .file-count {
    grid-column: 6;
    justify-self: end;
    color: var(--text2);
    font-size: 0.75rem;
    white-space: nowrap;
  }

  .content {
    flex: 1;
    overflow-y: auto;
    -webkit-overflow-scrolling: touch;
  }

  .loading {
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 64px;
  }

  .load-more {
    display: flex;
    align-items: center;
    justify-content: center;
    max-width: var(--page-max);
    margin: 0 auto;
    padding: 16px 0 24px;
  }

  .empty-state {
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    max-width: var(--page-max);
    margin: 0 auto;
    padding: 80px var(--page-pad);
    gap: 16px;
    color: var(--text2);
  }

  .search-results {
    width: 100%;
  }
  .search-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    width: 100%;
    max-width: var(--page-max);
    margin: 0 auto;
    padding: 8px var(--page-pad);
    font-size: 0.9rem;
    color: var(--text2);
  }

  @media (max-width: 768px) {
    /* 与数据行一致：移动端隐藏「修改时间」列。 */
    .sort-time { display: none; }
  }

  @media (max-width: 640px) {
    .header-inner { gap: 8px; }
    .header-center { max-width: none; }
    .header-right { gap: 4px; }
    /* 窄屏只保留图标，避免顶部按钮溢出。 */
    .header-right .btn-text { display: none; }
    .header-right .btn { padding: 4px 8px; }
    .logo-img { height: 24px; width: 24px; }
    .toolbar-inner { padding: 6px var(--page-pad); }
    .sort-inner { padding: 4px var(--page-pad); }
    .sort-btn { padding-top: 4px; padding-bottom: 4px; font-size: 0.75rem; }
  }
</style>
