import { startTransition, useCallback, useEffect, useRef, useState } from 'react'
import {
  copyToClipboard,
  isTauriRuntime,
  performWorkItemAction,
  pickScanDirectory,
  scanWorkspaces,
} from './bridge/runtime'
import { ConcurrencyControl } from './components/ConcurrencyControl'
import { ProjectFilterTabs } from './components/ProjectFilterTabs'
import { ThemeSwitcher } from './components/ThemeSwitcher'
import { WorkItemCard } from './components/WorkItemCard'
import { WorkItemDepGraph } from './components/WorkItemDepGraph'
import { WorkItemInfoModal } from './components/WorkItemInfoModal'
import { useOverviewStream } from './hooks/useOverviewStream'
import type {
  OverviewCounts,
  PushWorktreeResult,
  WorkItemActionKind,
  WorkItemProgress,
} from './types/overview'
import { workItemKey } from './utils/format'

type FilterKey =
  | 'all'
  | 'running'
  | 'waiting'
  | 'blocked'
  | 'merge_pending'
  | 'paused'
  | 'idle'
  | 'to_push'
  | 'pushed'
  | 'done_other'
  | 'cancelled'
  | 'archived'

type ViewMode = 'list' | 'graph'

interface FilterDef {
  key: FilterKey
  label: string
  alwaysShow: boolean
  highlightDotClass?: string
}

const FILTER_DEFS: readonly FilterDef[] = [
  { key: 'all', label: '全部', alwaysShow: true },
  { key: 'running', label: '执行中', alwaysShow: true },
  { key: 'waiting', label: '等待中', alwaysShow: false, highlightDotClass: 'status-info' },
  { key: 'blocked', label: '阻塞', alwaysShow: true },
  { key: 'merge_pending', label: '待合入', alwaysShow: true, highlightDotClass: 'status-warning' },
  { key: 'paused', label: '已暂停', alwaysShow: false },
  { key: 'idle', label: '待开始', alwaysShow: true },
  { key: 'to_push', label: '待推送', alwaysShow: true, highlightDotClass: 'status-info' },
  { key: 'pushed', label: '已推送', alwaysShow: true },
  { key: 'done_other', label: '其他完成', alwaysShow: false },
  { key: 'cancelled', label: '已终止', alwaysShow: false },
  { key: 'archived', label: '已归档', alwaysShow: false },
]

function isDoneToPush(item: WorkItemProgress): boolean {
  if (item.state !== 'done') {
    return false
  }
  return item.canPush || Boolean(item.commit?.integrated && !item.commit.pushed)
}

function isDonePushed(item: WorkItemProgress): boolean {
  return item.state === 'done' && Boolean(item.commit?.pushed)
}

function searchMatchRank(item: WorkItemProgress, normalizedQuery: string): number {
  const id = item.id.toLowerCase()
  if (id === normalizedQuery) {
    return 0
  }
  if (id.startsWith(normalizedQuery)) {
    return 1
  }
  if (id.includes(normalizedQuery)) {
    return 2
  }
  if (item.runId?.toLowerCase().includes(normalizedQuery) || item.title.toLowerCase().includes(normalizedQuery)) {
    return 3
  }
  return -1
}

function matchesFilter(item: WorkItemProgress, key: FilterKey): boolean {
  if (key === 'archived') {
    return Boolean(item.archived)
  }
  if (item.archived) {
    return false
  }
  switch (key) {
    case 'all':
      return true
    case 'to_push':
      return isDoneToPush(item)
    case 'pushed':
      return isDonePushed(item)
    case 'done_other':
      return item.state === 'done' && !isDoneToPush(item) && !isDonePushed(item)
    default:
      return item.state === key
  }
}

const ACTION_LABELS: Record<WorkItemActionKind, string> = {
  pause: '已发送暂停信号',
  resume: '已继续后台执行',
  retry: '已重新拉起阻塞节点',
  start: '已启动后台执行',
  start_now: '已跳过等待，立即启动',
  cancel: '已标记终止，不再执行',
  push: '已推送主分支',
  archive: '已归档工单',
  unarchive: '已取消归档，恢复到看板',
}

interface ToastMessage {
  id: number
  kind: 'success' | 'error'
  text: string
}

export function App() {
  const { snapshot, connection, bootstrapError, refresh } = useOverviewStream()
  const [filter, setFilter] = useState<FilterKey>('all')
  const [project, setProject] = useState<string>('all')
  const [viewMode, setViewMode] = useState<ViewMode>('list')
  const [expandedKeys, setExpandedKeys] = useState<Set<string>>(() => new Set())
  const [hasManualToggle, setHasManualToggle] = useState(false)
  const [busyKeys, setBusyKeys] = useState<Set<string>>(() => new Set())
  const [inspectKey, setInspectKey] = useState<string | null>(null)
  const [toast, setToast] = useState<ToastMessage | null>(null)
  const [showWebScan, setShowWebScan] = useState(false)
  const [scanInput, setScanInput] = useState('~/Documents/workspace')
  const [scanning, setScanning] = useState(false)
  const [syncingRemote, setSyncingRemote] = useState(false)
  const [searchQuery, setSearchQuery] = useState('')
  const searchInputRef = useRef<HTMLInputElement>(null)

  const nativeDesktop = isTauriRuntime()

  const showToast = useCallback((kind: 'success' | 'error', text: string) => {
    const id = Date.now()
    setToast({ id, kind, text })
    window.setTimeout(() => {
      setToast(current => (current?.id === id ? null : current))
    }, 3500)
  }, [])

  // Auto-expand the first running WorkItem on initial load until the user clicks a card.
  useEffect(() => {
    if (!snapshot || hasManualToggle || expandedKeys.size > 0) {
      return
    }
    const firstRunning = snapshot.items.find(item => !item.archived && item.state === 'running')
    if (!firstRunning) {
      return
    }
    const key = workItemKey(firstRunning.workspacePath, firstRunning.id)
    setExpandedKeys(new Set([key]))
  }, [snapshot, hasManualToggle, expandedKeys.size])

  useEffect(() => {
    function handleShortcut(event: KeyboardEvent) {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
        event.preventDefault()
        searchInputRef.current?.focus()
        searchInputRef.current?.select()
      }
    }
    window.addEventListener('keydown', handleShortcut)
    return () => window.removeEventListener('keydown', handleShortcut)
  }, [])

  const handleCopyText = useCallback(
    async (label: string, value: string): Promise<boolean> => {
      try {
        await copyToClipboard(value)
        showToast('success', `已复制 ${label}`)
        return true
      } catch {
        showToast('error', `复制 ${label} 失败`)
        return false
      }
    },
    [showToast]
  )

  const handleInspect = useCallback((item: WorkItemProgress) => {
    setInspectKey(workItemKey(item.workspacePath, item.id))
  }, [])

  const handleSelectProject = useCallback((nextProject: string) => {
    startTransition(() => {
      setProject(nextProject)
    })
  }, [])

  const handleCloseInspect = useCallback(() => {
    setInspectKey(null)
  }, [])

  const handleToggleExpand = useCallback((workspacePath: string, workItemId: string) => {
    const key = workItemKey(workspacePath, workItemId)
    setHasManualToggle(true)
    setExpandedKeys(prev => {
      const next = new Set(prev)
      if (next.has(key)) {
        next.delete(key)
      } else {
        next.add(key)
      }
      return next
    })
  }, [])

  const handleAction = useCallback(
    async (item: WorkItemProgress, action: WorkItemActionKind) => {
      const key = workItemKey(item.workspacePath, item.id)
      setBusyKeys(prev => {
        const next = new Set(prev)
        next.add(key)
        return next
      })
      try {
        const result = await performWorkItemAction(item, action)
        if (action === 'push') {
          const pushRes = result as PushWorktreeResult
          const msg = pushRes.alreadyUpToDate
            ? `${item.projectLabel} · ${pushRes.branch} 远端已是最新`
            : `${item.projectLabel} · 已推送分支 ${pushRes.branch}`
          showToast('success', msg)
        } else if (action === 'retry' && (item.state === 'merge_pending' || item.integration)) {
          showToast('success', `${item.projectLabel} · 已重新发起合入`)
        } else {
          showToast('success', `${item.projectLabel} · ${ACTION_LABELS[action]}`)
        }
        await refresh(action === 'push' ? { syncRemote: true } : undefined)
      } catch (err) {
        showToast('error', err instanceof Error ? err.message : '操作失败')
      } finally {
        setBusyKeys(prev => {
          const next = new Set(prev)
          next.delete(key)
          return next
        })
      }
    },
    [refresh, showToast]
  )

  const runScan = useCallback(
    async (rootDir: string) => {
      const trimmed = rootDir.trim()
      if (!trimmed) {
        return
      }
      setScanning(true)
      try {
        const res = await scanWorkspaces(trimmed)
        showToast('success', `扫描完成，发现 ${res.discovered} 个仓库`)
        setShowWebScan(false)
        await refresh()
      } catch (err) {
        showToast('error', err instanceof Error ? err.message : '扫描目录失败')
      } finally {
        setScanning(false)
      }
    },
    [refresh, showToast]
  )

  const handleSyncRemote = useCallback(async () => {
    setSyncingRemote(true)
    try {
      await refresh({ syncRemote: true })
      showToast('success', '已同步远端推送状态')
    } catch (err) {
      showToast('error', err instanceof Error ? err.message : '同步远端状态失败')
    } finally {
      setSyncingRemote(false)
    }
  }, [refresh, showToast])

  const handleScanButton = useCallback(async () => {
    if (nativeDesktop) {
      const picked = await pickScanDirectory()
      if (picked) {
        await runScan(picked)
      }
      return
    }
    setShowWebScan(prev => !prev)
  }, [nativeDesktop, runScan])

  const workspaces = snapshot?.workspaces ?? []
  const counts: OverviewCounts = snapshot?.counts ?? {
    total: 0,
    running: 0,
    waiting: 0,
    blocked: 0,
    mergePending: 0,
    paused: 0,
    idle: 0,
    done: 0,
    cancelled: 0,
    archived: 0,
  }

  const allItems = snapshot?.items ?? []
  const filterCounts: Record<FilterKey, number> = {
    all: 0,
    running: 0,
    waiting: 0,
    blocked: 0,
    merge_pending: 0,
    paused: 0,
    idle: 0,
    to_push: 0,
    pushed: 0,
    done_other: 0,
    cancelled: 0,
    archived: 0,
  }
  let depEdgeCount = 0
  for (const item of allItems) {
    if (item.archived) {
      filterCounts.archived++
      continue
    }
    filterCounts.all++
    depEdgeCount += item.dependsOn?.length ?? 0
    if (item.state === 'done') {
      if (isDoneToPush(item)) {
        filterCounts.to_push++
      } else if (isDonePushed(item)) {
        filterCounts.pushed++
      } else {
        filterCounts.done_other++
      }
    } else {
      filterCounts[item.state]++
    }
  }

  const normalizedQuery = searchQuery.trim().toLowerCase()
  const isSearching = normalizedQuery.length > 0

  const effectiveProject =
    project !== 'all' && workspaces.some(ws => ws.path === project) ? project : 'all'

  const statusFilteredItems = allItems.filter(item => matchesFilter(item, filter))

  const projectCounts = new Map<string, number>()
  for (const item of statusFilteredItems) {
    const projectId = item.projectPath || item.workspacePath
    projectCounts.set(projectId, (projectCounts.get(projectId) ?? 0) + 1)
  }

  const matchedSearchEntries = isSearching
    ? allItems
        .map((item, index) => ({ item, index, rank: searchMatchRank(item, normalizedQuery) }))
        .filter(entry => entry.rank >= 0)
        .sort((a, b) => a.rank - b.rank || a.index - b.index)
    : []

  const visibleItems = isSearching
    ? matchedSearchEntries.map(entry => entry.item)
    : effectiveProject === 'all'
      ? statusFilteredItems
      : statusFilteredItems.filter(
          item => (item.projectPath || item.workspacePath) === effectiveProject
        )

  const quickInspectTarget =
    isSearching && matchedSearchEntries.length > 0 && (matchedSearchEntries[0].rank === 0 || matchedSearchEntries.length === 1)
      ? matchedSearchEntries[0].item
      : null

  // Group archived items by project when viewing the Archived filter.
  const archivedGroups: Array<{ projectKey: string; label: string; items: WorkItemProgress[] }> = []
  if (!isSearching && filter === 'archived') {
    const byProject = new Map<string, { label: string; items: WorkItemProgress[] }>()
    for (const item of visibleItems) {
      const pKey = item.projectPath || item.workspacePath
      const existing = byProject.get(pKey)
      if (existing) {
        existing.items.push(item)
      } else {
        byProject.set(pKey, { label: item.projectLabel, items: [item] })
      }
    }
    for (const [projectKey, group] of byProject.entries()) {
      archivedGroups.push({ projectKey, label: group.label, items: group.items })
    }
    archivedGroups.sort((a, b) => a.label.localeCompare(b.label))
  }

  const workspaceErrors = workspaces.filter(ws => Boolean(ws.error))

  const visibleFilterDefs = FILTER_DEFS.filter(
    def => def.alwaysShow || filterCounts[def.key] > 0 || filter === def.key
  )

  const inspectItem =
    inspectKey !== null
      ? (snapshot?.items.find(item => workItemKey(item.workspacePath, item.id) === inspectKey) ?? null)
      : null

  const sseStatusClass =
    connection === 'live'
      ? 'status-success'
      : connection === 'error'
        ? 'status-error'
        : 'status-neutral'
  const sseLabel =
    connection === 'live' ? '实时同步' : connection === 'error' ? '重连中' : '连接中'

  return (
    <div className="min-h-screen bg-base-200 text-base-content">
      <header
        className="navbar sticky top-0 z-20 min-h-13 border-b border-base-300 bg-base-100/95 px-4 backdrop-blur"
        data-tauri-drag-region
      >
        <div className="navbar-start gap-3" data-tauri-drag-region>
          <span className="text-base font-semibold tracking-tight">jtao · 工单进度</span>
          <span className="hidden font-mono text-xs tabular-nums text-base-content/60 sm:inline">
            共 {counts.total} 单
            {counts.running > 0 ? ` · 执行中 ${counts.running}` : ''}
            {counts.waiting > 0 ? ` · 等待中 ${counts.waiting}` : ''}
            {counts.blocked > 0 ? ` · 阻塞 ${counts.blocked}` : ''}
            {counts.mergePending > 0 ? ` · 待合入 ${counts.mergePending}` : ''}
            {counts.paused > 0 ? ` · 已暂停 ${counts.paused}` : ''}
            {filterCounts.to_push > 0 ? (
              <span className="text-info">{` · 待推送 ${filterCounts.to_push}`}</span>
            ) : null}
            {` · 已推送 ${filterCounts.pushed}`}
            {filterCounts.done_other > 0 ? ` · 其他完成 ${filterCounts.done_other}` : ''}
            {counts.cancelled > 0 ? ` · 已终止 ${counts.cancelled}` : ''}
            {filterCounts.archived > 0 ? ` · 归档 ${filterCounts.archived}` : ''}
          </span>
        </div>

        <div className="navbar-end gap-2">
          <span className="badge badge-sm badge-ghost hidden font-mono sm:inline-flex">
            {workspaces.length} 个项目
          </span>
          <span className="badge badge-sm badge-ghost gap-1.5">
            <span className={`status status-xs ${sseStatusClass}`} aria-hidden="true" />
            <span>{sseLabel}</span>
          </span>
          <button
            type="button"
            className="btn btn-xs btn-ghost"
            disabled={syncingRemote}
            title="立即对齐各仓库远端分支真实推送状态"
            onClick={() => void handleSyncRemote()}
          >
            {syncingRemote ? <span className="loading loading-spinner loading-xs" /> : null}
            <span>同步远端</span>
          </button>
          <button
            type="button"
            className="btn btn-xs btn-ghost"
            disabled={scanning}
            onClick={() => void handleScanButton()}
          >
            {scanning ? <span className="loading loading-spinner loading-xs" /> : null}
            <span>扫描目录</span>
          </button>
          <ConcurrencyControl
            status={snapshot?.concurrency}
            onUpdated={() => {
              showToast('success', '并发设置已保存')
              void refresh()
            }}
            onError={message => showToast('error', message)}
          />
          <ThemeSwitcher />
        </div>
      </header>

      <main className="mx-auto max-w-5xl space-y-3 px-4 py-4">
        {showWebScan ? (
          <form
            className="card card-border border-base-300 bg-base-100"
            onSubmit={event => {
              event.preventDefault()
              void runScan(scanInput)
            }}
          >
            <div className="card-body flex-row flex-wrap items-center gap-2 p-3">
              <input
                type="text"
                value={scanInput}
                onChange={event => setScanInput(event.target.value)}
                placeholder="输入代码根目录，例如 ~/Documents/workspace"
                className="input input-sm flex-1 font-mono text-xs"
              />
              <button type="submit" className="btn btn-sm btn-primary" disabled={scanning}>
                {scanning ? <span className="loading loading-spinner loading-xs" /> : null}
                <span>开始扫描</span>
              </button>
              <button
                type="button"
                className="btn btn-sm btn-ghost"
                onClick={() => setShowWebScan(false)}
              >
                取消
              </button>
            </div>
          </form>
        ) : null}

        <section className="space-y-2" aria-label="筛选条件">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap items-center gap-1.5" role="tablist" aria-label="按状态筛选">
              {visibleFilterDefs.map(def => {
                const selected = filter === def.key
                const count = filterCounts[def.key]
                return (
                  <button
                    key={def.key}
                    type="button"
                    role="tab"
                    aria-selected={selected}
                    className={`btn btn-xs ${selected ? 'btn-primary' : 'btn-ghost bg-base-100 border-base-300'}`}
                    onClick={() => {
                      startTransition(() => {
                        setFilter(def.key)
                      })
                    }}
                  >
                    {!selected && def.highlightDotClass && count > 0 ? (
                      <span className={`status status-xs ${def.highlightDotClass}`} aria-hidden="true" />
                    ) : null}
                    <span>{def.label}</span>
                    <span className="font-mono tabular-nums opacity-75">{count}</span>
                  </button>
                )
              })}
            </div>

            <div className="flex flex-wrap items-center gap-2 shrink-0">
              <label className="input input-xs w-52 bg-base-100 sm:w-64">
                <svg
                  className="h-3.5 w-3.5 shrink-0 opacity-50"
                  xmlns="http://www.w3.org/2000/svg"
                  viewBox="0 0 24 24"
                  fill="none"
                  stroke="currentColor"
                  strokeWidth="2.2"
                  strokeLinecap="round"
                  strokeLinejoin="round"
                  aria-hidden="true"
                >
                  <circle cx="11" cy="11" r="8" />
                  <path d="m21 21-4.3-4.3" />
                </svg>
                <input
                  ref={searchInputRef}
                  type="text"
                  value={searchQuery}
                  onChange={event => setSearchQuery(event.target.value)}
                  onKeyDown={event => {
                    if (event.key === 'Escape') {
                      setSearchQuery('')
                      searchInputRef.current?.blur()
                    } else if (event.key === 'Enter' && quickInspectTarget) {
                      event.preventDefault()
                      handleInspect(quickInspectTarget)
                    }
                  }}
                  placeholder="按工单 ID 查找（含归档）"
                  className="grow font-mono text-xs"
                  aria-label="按工单 ID 查找"
                />
                {searchQuery ? (
                  <button
                    type="button"
                    className="btn btn-xs btn-ghost h-4 min-h-0 px-1 text-base-content/60"
                    aria-label="清除搜索"
                    onClick={() => {
                      setSearchQuery('')
                      searchInputRef.current?.focus()
                    }}
                  >
                    ×
                  </button>
                ) : (
                  <kbd className="kbd kbd-xs opacity-60">⌘K</kbd>
                )}
              </label>

              <div className="join shrink-0" role="group" aria-label="视图切换">
                <button
                  type="button"
                  className={`btn btn-xs join-item ${viewMode === 'list' ? 'btn-neutral' : 'btn-ghost bg-base-100 border-base-300'}`}
                  onClick={() => setViewMode('list')}
                >
                  列表
                </button>
                <button
                  type="button"
                  className={`btn btn-xs join-item gap-1 ${viewMode === 'graph' ? 'btn-neutral' : 'btn-ghost bg-base-100 border-base-300'}`}
                  onClick={() => setViewMode('graph')}
                >
                  <span>依赖图</span>
                  {depEdgeCount > 0 ? (
                    <span className="font-mono text-[10px] opacity-80">{depEdgeCount}</span>
                  ) : null}
                </button>
              </div>
            </div>
          </div>

          {isSearching ? (
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-box border border-base-300 bg-base-100 px-3 py-1.5 text-xs">
              <div className="flex flex-wrap items-center gap-2 text-base-content/75">
                <span>
                  按 <span className="font-mono font-semibold text-base-content">{searchQuery.trim()}</span> 全局检索（含归档）：共{' '}
                  <span className="font-mono font-semibold tabular-nums text-base-content">{visibleItems.length}</span> 单
                </span>
                {quickInspectTarget ? (
                  <span className="text-[11px] text-base-content/55">按 Enter 直接打开详情</span>
                ) : null}
              </div>
              <button
                type="button"
                className="btn btn-xs btn-ghost"
                onClick={() => setSearchQuery('')}
              >
                清除搜索
              </button>
            </div>
          ) : workspaces.length > 1 ? (
            <ProjectFilterTabs
              workspaces={workspaces}
              effectiveProject={effectiveProject}
              totalCount={statusFilteredItems.length}
              projectCounts={projectCounts}
              onSelectProject={handleSelectProject}
            />
          ) : null}
        </section>

        {bootstrapError ? (
          <div role="alert" className="alert alert-soft alert-error text-xs">
            <span>{bootstrapError}</span>
          </div>
        ) : null}

        {workspaceErrors.length > 0 ? (
          <div role="alert" className="alert alert-soft alert-error flex-col items-start gap-1 text-xs">
            {workspaceErrors.map(ws => (
              <div key={ws.path}>
                无法读取 {ws.label}：{ws.error}
              </div>
            ))}
          </div>
        ) : null}

        {snapshot === null ? (
          <div className="card card-border border-base-300 bg-base-100">
            <div className="card-body items-center py-12 text-sm text-base-content/60">
              <span className="loading loading-spinner loading-sm" />
              <span>正在连接本地 jtao 工单服务…</span>
            </div>
          </div>
        ) : snapshot.items.length === 0 ? (
          <div className="card card-border border-dashed border-base-300 bg-base-100">
            <div className="card-body items-center gap-2 py-12 text-center">
              <h2 className="text-sm font-medium">还没有可展示的工单</h2>
              <p className="text-xs text-base-content/60">
                点击右上角「扫描目录」自动发现已有工单仓库，或先使用 jtao 创建工单。
              </p>
            </div>
          </div>
        ) : visibleItems.length === 0 ? (
          <div className="card card-border border-dashed border-base-300 bg-base-100">
            <div className="card-body items-center gap-2 py-10 text-center text-xs text-base-content/60">
              <span>
                {isSearching
                  ? `未找到匹配「${searchQuery.trim()}」的工单（已检索全部状态与已归档工单）`
                  : '当前筛选条件下暂无工单'}
              </span>
              {isSearching ? (
                <button
                  type="button"
                  className="btn btn-xs btn-ghost"
                  onClick={() => setSearchQuery('')}
                >
                  清除搜索
                </button>
              ) : null}
            </div>
          </div>
        ) : viewMode === 'graph' ? (
          <WorkItemDepGraph
            items={visibleItems}
            allItems={allItems}
            onInspect={handleInspect}
          />
        ) : !isSearching && filter === 'archived' ? (
          <div className="space-y-4">
            {archivedGroups.map(group => (
              <section key={group.projectKey} className="space-y-2">
                <div className="flex items-center justify-between border-b border-base-300 pb-1.5">
                  <div className="flex items-center gap-2">
                    <span className="badge badge-sm badge-ghost font-mono text-xs font-semibold">
                      {group.label}
                    </span>
                    <span className="font-mono text-xs text-base-content/55">
                      {group.items.length} 个已归档工单
                    </span>
                  </div>
                </div>
                <div className="space-y-2.5">
                  {group.items.map(item => {
                    const key = workItemKey(item.workspacePath, item.id)
                    return (
                      <WorkItemCard
                        key={key}
                        item={item}
                        expanded={expandedKeys.has(key)}
                        busy={busyKeys.has(key)}
                        onToggleExpand={handleToggleExpand}
                        onAction={handleAction}
                        onInspect={handleInspect}
                        onCopyText={handleCopyText}
                      />
                    )
                  })}
                </div>
              </section>
            ))}
          </div>
        ) : (
          <div className="space-y-2.5">
            {visibleItems.map(item => {
              const key = workItemKey(item.workspacePath, item.id)
              return (
                <WorkItemCard
                  key={key}
                  item={item}
                  expanded={expandedKeys.has(key)}
                  busy={busyKeys.has(key)}
                  onToggleExpand={handleToggleExpand}
                  onAction={handleAction}
                  onInspect={handleInspect}
                  onCopyText={handleCopyText}
                />
              )
            })}
          </div>
        )}
      </main>

      <WorkItemInfoModal
        item={inspectItem}
        busy={inspectKey !== null && busyKeys.has(inspectKey)}
        onAction={handleAction}
        onClose={handleCloseInspect}
        onCopy={handleCopyText}
      />

      {toast ? (
        <div className="toast toast-end toast-bottom z-30">
          <div
            role="alert"
            className={`alert alert-soft text-xs shadow-sm ${
              toast.kind === 'error' ? 'alert-error' : 'alert-success'
            }`}
          >
            <span>{toast.text}</span>
          </div>
        </div>
      ) : null}
    </div>
  )
}
