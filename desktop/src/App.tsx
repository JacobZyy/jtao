import { startTransition, useCallback, useEffect, useState } from 'react'
import {
  isTauriRuntime,
  performWorkItemAction,
  pickScanDirectory,
  scanWorkspaces,
} from './bridge/runtime'
import { ThemeSwitcher } from './components/ThemeSwitcher'
import { WorkItemCard } from './components/WorkItemCard'
import { WorkItemInfoModal } from './components/WorkItemInfoModal'
import { useOverviewStream } from './hooks/useOverviewStream'
import type {
  OverviewCounts,
  ProgressState,
  PushWorktreeResult,
  WorkItemActionKind,
  WorkItemProgress,
} from './types/overview'
import { workItemKey } from './utils/format'

type FilterKey = 'all' | ProgressState

interface FilterDef {
  key: FilterKey
  label: string
  alwaysShow: boolean
}

const FILTER_DEFS: readonly FilterDef[] = [
  { key: 'all', label: '全部', alwaysShow: true },
  { key: 'running', label: '执行中', alwaysShow: true },
  { key: 'blocked', label: '阻塞', alwaysShow: true },
  { key: 'paused', label: '已暂停', alwaysShow: false },
  { key: 'idle', label: '待开始', alwaysShow: true },
  { key: 'done', label: '已完成', alwaysShow: true },
  { key: 'cancelled', label: '已终止', alwaysShow: false },
]

const ACTION_LABELS: Record<WorkItemActionKind, string> = {
  pause: '已发送暂停信号',
  resume: '已继续后台执行',
  retry: '已重新拉起阻塞节点',
  start: '已启动后台执行',
  cancel: '已标记终止，不再执行',
  push: '已推送主分支',
}

interface ToastMessage {
  id: number
  kind: 'success' | 'error'
  text: string
}

function countForFilter(counts: OverviewCounts, key: FilterKey): number {
  if (key === 'all') {
    return counts.total
  }
  return counts[key]
}

export function App() {
  const { snapshot, connection, bootstrapError, refresh } = useOverviewStream()
  const [filter, setFilter] = useState<FilterKey>('all')
  const [project, setProject] = useState<string>('all')
  const [expandedKeys, setExpandedKeys] = useState<Set<string>>(() => new Set())
  const [hasManualToggle, setHasManualToggle] = useState(false)
  const [busyKeys, setBusyKeys] = useState<Set<string>>(() => new Set())
  const [inspectKey, setInspectKey] = useState<string | null>(null)
  const [toast, setToast] = useState<ToastMessage | null>(null)
  const [showWebScan, setShowWebScan] = useState(false)
  const [scanInput, setScanInput] = useState('~/Documents/workspace')
  const [scanning, setScanning] = useState(false)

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
    const firstRunning = snapshot.items.find(item => item.state === 'running')
    if (!firstRunning) {
      return
    }
    const key = workItemKey(firstRunning.workspacePath, firstRunning.id)
    setExpandedKeys(new Set([key]))
  }, [snapshot, hasManualToggle, expandedKeys.size])

  const handleCopyText = useCallback(
    (label: string, value: string) => {
      void navigator.clipboard
        .writeText(value)
        .then(() => showToast('success', `已复制 ${label}`))
        .catch(() => showToast('error', `复制 ${label} 失败`))
    },
    [showToast]
  )

  const handleCopyHash = useCallback(
    (hash: string, shortHash: string) => {
      handleCopyText(`提交哈希 ${shortHash}`, hash)
    },
    [handleCopyText]
  )

  const handleInspect = useCallback((item: WorkItemProgress) => {
    setInspectKey(workItemKey(item.workspacePath, item.id))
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
        } else {
          showToast('success', `${item.projectLabel} · ${ACTION_LABELS[action]}`)
        }
        await refresh()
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
    blocked: 0,
    paused: 0,
    idle: 0,
    done: 0,
    cancelled: 0,
  }

  const effectiveProject =
    project !== 'all' && workspaces.some(ws => ws.path === project) ? project : 'all'

  const visibleItems = (snapshot?.items ?? []).filter(item => {
    if (filter !== 'all' && item.state !== filter) {
      return false
    }
    if (effectiveProject !== 'all' && item.workspacePath !== effectiveProject) {
      return false
    }
    return true
  })

  const workspaceErrors = workspaces.filter(ws => Boolean(ws.error))

  const visibleFilterDefs = FILTER_DEFS.filter(
    def => def.alwaysShow || countForFilter(counts, def.key) > 0 || filter === def.key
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
            {counts.blocked > 0 ? ` · 阻塞 ${counts.blocked}` : ''}
            {counts.paused > 0 ? ` · 已暂停 ${counts.paused}` : ''}
            {` · 已完成 ${counts.done}`}
            {counts.cancelled > 0 ? ` · 已终止 ${counts.cancelled}` : ''}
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
            disabled={scanning}
            onClick={() => void handleScanButton()}
          >
            {scanning ? <span className="loading loading-spinner loading-xs" /> : null}
            <span>扫描目录</span>
          </button>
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

        <section className="flex flex-wrap items-center justify-between gap-2" aria-label="筛选条件">
          <div className="flex flex-wrap items-center gap-1.5" role="tablist" aria-label="按状态筛选">
            {visibleFilterDefs.map(def => {
              const selected = filter === def.key
              const count = countForFilter(counts, def.key)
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
                  <span>{def.label}</span>
                  <span className="font-mono tabular-nums opacity-75">{count}</span>
                </button>
              )
            })}
          </div>

          {workspaces.length > 1 ? (
            <select
              aria-label="按项目筛选"
              value={effectiveProject}
              onChange={event => {
                const next = event.target.value
                startTransition(() => {
                  setProject(next)
                })
              }}
              className="select select-sm w-auto min-w-40 bg-base-100"
            >
              <option value="all">全部项目 ({workspaces.length})</option>
              {workspaces.map(ws => (
                <option key={ws.path} value={ws.path}>
                  {ws.label} ({ws.workItemCount})
                </option>
              ))}
            </select>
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
            <div className="card-body items-center py-10 text-center text-xs text-base-content/60">
              当前筛选条件下暂无工单
            </div>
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
                  onCopyHash={handleCopyHash}
                />
              )
            })}
          </div>
        )}
      </main>

      <WorkItemInfoModal
        item={inspectItem}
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
