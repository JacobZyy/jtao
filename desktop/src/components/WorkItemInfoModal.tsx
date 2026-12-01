import { memo, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { fetchWorkItemLog } from '../bridge/runtime'
import type {
  NodeProgress,
  ProgressState,
  WorkItemActionKind,
  WorkItemLogResponse,
  WorkItemProgress,
} from '../types/overview'
import { formatDurationMs, formatRelativeTime } from '../utils/format'
import { DagGraph, type DagEdgeItem, type DagNodeItem, type DagTone } from './DagGraph'
import { LiveElapsed } from './LiveElapsed'

const STATE_META: Record<ProgressState, { label: string; badgeClass: string }> = {
  running: { label: '执行中', badgeClass: 'badge-primary' },
  waiting: { label: '等待依赖', badgeClass: 'badge-info' },
  blocked: { label: '已阻塞', badgeClass: 'badge-error' },
  merge_pending: { label: '待合入', badgeClass: 'badge-warning' },
  paused: { label: '已暂停', badgeClass: 'badge-warning' },
  idle: { label: '待开始', badgeClass: 'badge-ghost' },
  done: { label: '已完成', badgeClass: 'badge-success' },
  cancelled: { label: '已终止', badgeClass: 'badge-ghost' },
}

type ModalTab = 'log' | 'node' | 'meta'

function nodeTone(status: NodeProgress['status']): DagTone {
  switch (status) {
    case 'done':
      return 'done'
    case 'active':
      return 'active'
    case 'blocked':
    case 'failed':
      return 'blocked'
    default:
      return 'pending'
  }
}

function nodeStatusLabel(node: NodeProgress): string {
  switch (node.status) {
    case 'done':
      return node.elapsedMs > 0 ? `✓ ${formatDurationMs(node.elapsedMs)}` : '✓ 完成'
    case 'active':
      return '执行中'
    case 'blocked':
    case 'failed':
      return node.lastFailureLabel || '阻塞'
    case 'skipped':
      return '已跳过'
    default:
      return '待调度'
  }
}

function gateLabel(node: NodeProgress, integrationNodeId?: string): string | undefined {
  if (node.id === integrationNodeId) return '合入节点'
  if (node.nodeKind === 'merge_gate') return '合并门禁'
}

function defaultSelectedNodeId(item: WorkItemProgress): string | null {
  if (item.state === 'merge_pending' && item.integrationNodeId) return item.integrationNodeId
  const active = item.nodes.find(n => n.status === 'active')
  if (active) return active.id
  const blocked = item.nodes.find(n => n.status === 'blocked' || n.status === 'failed')
  if (blocked) return blocked.id
  const retried = item.nodes.find(n => n.retryCount > 0)
  if (retried) return retried.id
  return item.nodes[0]?.id ?? null
}

interface InfoRowProps {
  rowKey: string
  label: string
  value: string
  mono?: boolean
  copyValue?: string
  copyLabel?: string
  copiedKey: string | null
  extraAction?: React.ReactNode
  badge?: React.ReactNode
  onCopy: (key: string, label: string, value: string) => void
}

function InfoRow({
  rowKey,
  label,
  value,
  mono = true,
  copyValue,
  copyLabel,
  copiedKey,
  extraAction,
  badge,
  onCopy,
}: InfoRowProps) {
  const isCopied = copiedKey === rowKey
  return (
    <div className="flex items-start justify-between gap-2 rounded-box bg-base-200/70 px-3 py-2">
      <div className="min-w-0 flex-1 space-y-0.5">
        <div className="flex flex-wrap items-center gap-1.5 text-[11px] font-medium text-base-content/55">
          <span>{label}</span>
          {badge}
        </div>
        <div
          className={`whitespace-pre-line break-all text-xs text-base-content ${mono ? 'font-mono' : ''}`}
        >
          {value}
        </div>
      </div>
      <div className="flex shrink-0 items-center gap-1">
        {extraAction}
        {copyValue ? (
          <button
            type="button"
            className={`btn btn-xs btn-ghost shrink-0 ${
              isCopied ? 'text-success' : 'text-base-content/65 hover:text-base-content'
            }`}
            onClick={() => onCopy(rowKey, copyLabel ?? label, copyValue)}
          >
            {isCopied ? '✓ 已复制' : '复制'}
          </button>
        ) : null}
      </div>
    </div>
  )
}

function buildRuntimeSummary(item: WorkItemProgress): string {
  const lines = [
    `runId: ${item.runId || '-'}`,
    `workItemId: ${item.id}`,
    `pid: ${item.ownerPid ? String(item.ownerPid) : '-'}`,
  ]
  if (item.originSessionId) {
    lines.push(`originSession: ${item.originClient || 'session'}:${item.originSessionId}`)
  }
  return lines.join('\n')
}

function formatRunSummary(item: WorkItemProgress): string {
  if (!item.mode) {
    return '尚未启动后台运行'
  }
  const parts = [
    item.provider ? `${item.mode.toUpperCase()} · ${item.provider}` : item.mode.toUpperCase(),
  ]
  if (item.runStatus) {
    parts.push(`status=${item.runStatus}`)
  }
  if (item.maxIterations && item.maxIterations > 0) {
    parts.push(`iter ${item.currentIteration ?? 0}/${item.maxIterations}`)
  }
  if (item.totalElapsedMs > 0) {
    parts.push(`累计耗时 ${formatDurationMs(item.totalElapsedMs)}`)
  }
  return parts.join(' · ')
}

interface WorkItemInfoModalProps {
  item: WorkItemProgress | null
  busy: boolean
  initialTab?: ModalTab
  onAction: (item: WorkItemProgress, action: WorkItemActionKind) => void
  onClose: () => void
  onCopy: (label: string, value: string) => Promise<boolean>
}

export const WorkItemInfoModal = memo(function WorkItemInfoModal({
  item,
  busy,
  initialTab,
  onAction,
  onClose,
  onCopy,
}: WorkItemInfoModalProps) {
  const dialogRef = useRef<HTMLDialogElement>(null)
  const logBoxRef = useRef<HTMLPreElement>(null)
  const [activeTab, setActiveTab] = useState<ModalTab>('log')
  const [selectedNodeId, setSelectedNodeId] = useState<string | null>(null)
  const [logState, setLogState] = useState<WorkItemLogResponse | null>(null)
  const [logLoading, setLogLoading] = useState(false)
  const [logError, setLogError] = useState<string | null>(null)
  const [copiedKey, setCopiedKey] = useState<string | null>(null)
  const [copiedHint, setCopiedHint] = useState<string | null>(null)
  const hintTimerRef = useRef<number | null>(null)
  const lastItemKeyRef = useRef<string | null>(null)

  const itemKey = item ? `${item.workspacePath}::${item.id}` : null

  useEffect(() => {
    const dialog = dialogRef.current
    if (!dialog) {
      return
    }
    if (item && !dialog.open) {
      setCopiedKey(null)
      setCopiedHint(null)
      dialog.showModal()
    } else if (!item && dialog.open) {
      dialog.close()
    }
  }, [item])

  useEffect(() => {
    if (!item || itemKey === lastItemKeyRef.current) {
      return
    }
    lastItemKeyRef.current = itemKey
    setSelectedNodeId(defaultSelectedNodeId(item))
    if (initialTab) {
      setActiveTab(initialTab)
    } else if (item.state === 'merge_pending' || item.integration) {
      setActiveTab('meta')
    } else if (item.nodes.some(n => n.retryCount > 0)) {
      setActiveTab('node')
    } else {
      setActiveTab('log')
    }
    setLogState(null)
    setLogError(null)
  }, [item, itemKey, initialTab])

  useEffect(() => {
    if (!item) {
      lastItemKeyRef.current = null
    }
  }, [item])

  useEffect(() => {
    return () => {
      if (hintTimerRef.current !== null) {
        window.clearTimeout(hintTimerRef.current)
      }
    }
  }, [])

  const loadLog = useCallback(
    async (silent = false) => {
      if (!item) return
      if (!silent) {
        setLogLoading(true)
      }
      try {
        const res = await fetchWorkItemLog(item.workspacePath, item.id)
        setLogState(res)
        setLogError(null)
        if (logBoxRef.current) {
          logBoxRef.current.scrollTop = logBoxRef.current.scrollHeight
        }
      } catch (err) {
        setLogError(err instanceof Error ? err.message : '读取日志失败')
      } finally {
        if (!silent) {
          setLogLoading(false)
        }
      }
    },
    [item]
  )

  // Fetch log immediately when switching to log tab or opening modal, and poll while live.
  useEffect(() => {
    if (!item || activeTab !== 'log') {
      return
    }
    void loadLog(false)
    if (!item.liveProcess) {
      return
    }
    const timer = window.setInterval(() => {
      void loadLog(true)
    }, 2500)
    return () => {
      window.clearInterval(timer)
    }
  }, [item, activeTab, loadLog])

  const handleCopy = useCallback(
    async (key: string, label: string, value: string) => {
      const ok = await onCopy(label, value)
      if (!ok) {
        setCopiedKey(null)
        setCopiedHint(`复制 ${label} 失败`)
        return
      }
      setCopiedKey(key)
      setCopiedHint(`✓ 已复制 ${label}`)
      if (hintTimerRef.current !== null) {
        window.clearTimeout(hintTimerRef.current)
      }
      hintTimerRef.current = window.setTimeout(() => {
        setCopiedKey(null)
        setCopiedHint(null)
      }, 2000)
    },
    [onCopy]
  )

  const dagNodes = useMemo<DagNodeItem[]>(() => {
    if (!item) return []
    return item.nodes.map(node => {
      const awaitingIntegration = item.state === 'merge_pending' && node.id === item.integrationNodeId
      return {
        id: node.id,
        eyebrow: node.id,
        tag: gateLabel(node, item.integrationNodeId) ?? node.role,
        title: node.title,
        meta: awaitingIntegration ? '待合入' : nodeStatusLabel(node),
        tone: awaitingIntegration ? 'warning' : nodeTone(node.status),
        badge: node.retryCount > 0 ? `重试 ${node.retryCount}/${node.maxRetries}` : undefined,
      }
    })
  }, [item])

  const dagEdges = useMemo<DagEdgeItem[]>(() => {
    if (!item?.edges) return []
    return item.edges.map(e => ({ from: e.fromNodeId, to: e.toNodeId }))
  }, [item])

  const selectedNode = useMemo<NodeProgress | null>(() => {
    if (!item || item.nodes.length === 0) return null
    return item.nodes.find(n => n.id === selectedNodeId) ?? item.nodes[0]
  }, [item, selectedNodeId])

  const mergePending = item?.state === 'merge_pending'
  const selectedGateLabel = selectedNode ? gateLabel(selectedNode, item?.integrationNodeId) : undefined
  const selectedNodeMergePending = mergePending && selectedNode?.id === item.integrationNodeId
  const integration = item?.integration
  const integrationFiles = integration?.status === 'conflict' ? integration.conflictFiles : integration?.dirtyFiles
  const integrationTextClass = mergePending ? 'text-warning' : 'text-error'
  const stateMeta = item ? STATE_META[item.state] : null
  const modalStateLabel =
    item && stateMeta
      ? item.state === 'blocked' && item.integration
        ? item.integration.status === 'conflict'
          ? '合入冲突'
          : '合入阻塞'
        : stateMeta.label
      : ''

  const conversationUri =
    item?.originSessionId &&
    (item.originClient === 'antigravity' ||
      item.originClient === 'gemini' ||
      Boolean(item.originTranscriptPath))
      ? `conversation://${item.originSessionId}`
      : null

  return (
    <dialog
      ref={dialogRef}
      id="workitem-info-modal"
      className="modal"
      onClose={onClose}
    >
      <div className="modal-box flex max-h-[88vh] w-[94vw] max-w-5xl flex-col border border-base-300 bg-base-100 p-5">
        {item && stateMeta ? (
          <>
            <div className="flex shrink-0 items-start justify-between gap-3 border-b border-base-300 pb-3">
              <div className="min-w-0 space-y-1">
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="badge badge-xs badge-ghost font-mono">{item.projectLabel}</span>
                  <span className={`badge badge-xs badge-soft ${stateMeta.badgeClass}`}>
                    {modalStateLabel}
                  </span>
                  <span className="font-mono text-[11px] tabular-nums text-base-content/60">
                    {item.doneNodes}/{item.totalNodes} 节点
                  </span>
                  {item.ownerPid ? (
                    <span className="font-mono text-[11px] text-base-content/55">
                      · PID {item.ownerPid}
                    </span>
                  ) : null}
                  <span className="font-mono text-[11px] text-base-content/50">
                    · 更新于 {formatRelativeTime(item.updatedAt)}
                  </span>
                </div>
                <h3 className="text-base font-semibold leading-snug text-base-content">
                  {item.title}
                </h3>
                <button
                  type="button"
                  className={`inline-flex cursor-pointer items-center gap-1 font-mono text-xs transition-colors ${
                    copiedKey === 'headerWorkItemId'
                      ? 'text-success'
                      : 'text-base-content/55 hover:text-base-content'
                  }`}
                  onClick={() => void handleCopy('headerWorkItemId', 'workItemId', item.id)}
                >
                  <span>{item.id}</span>
                  <span className="text-[11px]">
                    {copiedKey === 'headerWorkItemId' ? '✓ 已复制' : '复制 ID'}
                  </span>
                </button>
              </div>
              <form method="dialog">
                <button
                  type="submit"
                  className="btn btn-xs btn-circle btn-ghost text-base-content/60"
                  aria-label="关闭弹窗"
                >
                  ✕
                </button>
              </form>
            </div>

            <div className="mt-3 grid min-h-0 flex-1 grid-cols-1 gap-4 overflow-hidden lg:grid-cols-[1.2fr_1fr]">
              {/* Left pane: Interactive Task DAG */}
              <div className="flex min-h-0 flex-col gap-2 overflow-hidden">
                <div className="flex items-center justify-between text-xs text-base-content/65">
                  <span className="font-medium text-base-content">任务有向图（DAG）</span>
                  <span className="text-[11px]">点击节点查看详情与重试明细</span>
                </div>

                <div className="min-h-0 flex-1 overflow-auto">
                  <DagGraph
                    nodes={dagNodes}
                    edges={dagEdges}
                    selectedId={selectedNode?.id ?? null}
                    onSelect={nodeId => {
                      setSelectedNodeId(nodeId)
                      setActiveTab('node')
                    }}
                  />
                </div>

                <div className="flex flex-wrap items-center gap-3 text-[11px] text-base-content/60">
                  <span className="inline-flex items-center gap-1">
                    <span className="status status-xs status-success" />
                    通过
                  </span>
                  <span className="inline-flex items-center gap-1">
                    <span className="status status-xs status-primary" />
                    执行中
                  </span>
                  <span className="inline-flex items-center gap-1">
                    <span className="status status-xs status-neutral" />
                    待调度
                  </span>
                  <span className="inline-flex items-center gap-1">
                    <span className="status status-xs status-error" />
                    阻塞
                  </span>
                  {mergePending ? (
                    <span className="inline-flex items-center gap-1">
                      <span className="status status-xs status-warning" />
                      待合入
                    </span>
                  ) : null}
                </div>
              </div>

              {/* Right pane: Tabbed Live Logs / Selected Node Inspector / Runtime Info */}
              <div className="flex min-h-0 flex-col overflow-hidden rounded-box border border-base-300 bg-base-100">
                <div
                  role="tablist"
                  className="tabs tabs-border tabs-sm shrink-0 border-b border-base-300 px-2"
                >
                  <button
                    type="button"
                    role="tab"
                    aria-selected={activeTab === 'log'}
                    className={`tab text-xs ${activeTab === 'log' ? 'tab-active font-medium' : ''}`}
                    onClick={() => setActiveTab('log')}
                  >
                    实时日志
                    {item.liveProcess ? (
                      <span className="status status-xs status-success ml-1.5" />
                    ) : null}
                  </button>
                  <button
                    type="button"
                    role="tab"
                    aria-selected={activeTab === 'node'}
                    className={`tab text-xs ${activeTab === 'node' ? 'tab-active font-medium' : ''}`}
                    onClick={() => setActiveTab('node')}
                  >
                    节点详情
                    {selectedNode && selectedNode.retryCount > 0 ? (
                      <span className="badge badge-xs badge-soft badge-warning ml-1.5 font-mono">
                        {selectedNode.retryCount}
                      </span>
                    ) : null}
                  </button>
                  <button
                    type="button"
                    role="tab"
                    aria-selected={activeTab === 'meta'}
                    className={`tab text-xs ${activeTab === 'meta' ? 'tab-active font-medium' : ''}`}
                    onClick={() => setActiveTab('meta')}
                  >
                    运行信息
                    {mergePending || integration ? (
                      <span className={`status status-xs ml-1.5 ${mergePending ? 'status-warning' : 'status-error'}`} />
                    ) : null}
                  </button>
                </div>

                <div className="min-h-0 flex-1 overflow-y-auto p-3">
                  {activeTab === 'log' ? (
                    <div className="flex h-full min-h-60 flex-col gap-2">
                      {selectedNode ? (
                        <div className="shrink-0 rounded-box bg-base-200/70 px-3 py-2 text-xs">
                          <div className="flex items-center justify-between gap-2">
                            <span className="truncate font-mono font-medium text-base-content">
                              {selectedNode.id}
                            </span>
                            <span className="shrink-0 font-mono text-[11px] text-base-content/60">
                              <LiveElapsed
                                startedAt={selectedNode.startedAt}
                                baseElapsedMs={selectedNode.elapsedMs}
                                active={selectedNode.status === 'active' && item.liveProcess}
                              />
                            </span>
                          </div>
                          {selectedNode.summary || selectedNode.retryReason ? (
                            <p className="mt-1 line-clamp-3 text-[11px] text-base-content/75">
                              {selectedNode.retryReason || selectedNode.summary}
                            </p>
                          ) : null}
                        </div>
                      ) : null}

                      <div className="flex shrink-0 items-center justify-between gap-2 text-[11px] text-base-content/55">
                        <span className="truncate font-mono" title={logState?.logPath || item.logPath}>
                          {logState?.logPath || item.logPath || '尚未生成运行日志'}
                        </span>
                        <div className="flex shrink-0 items-center gap-1">
                          <button
                            type="button"
                            className="btn btn-xs btn-ghost h-6 min-h-6 px-2 text-[11px]"
                            disabled={logLoading}
                            onClick={() => void loadLog(false)}
                          >
                            {logLoading ? <span className="loading loading-spinner loading-xs" /> : '刷新'}
                          </button>
                          {logState?.content ? (
                            <button
                              type="button"
                              className={`btn btn-xs btn-ghost h-6 min-h-6 px-2 text-[11px] ${
                                copiedKey === 'logContent' ? 'text-success' : ''
                              }`}
                              onClick={() => void handleCopy('logContent', '运行日志', logState.content)}
                            >
                              {copiedKey === 'logContent' ? '✓ 已复制' : '复制日志'}
                            </button>
                          ) : null}
                        </div>
                      </div>

                      {logError ? (
                        <div className="alert alert-soft alert-error py-2 text-xs">{logError}</div>
                      ) : null}

                      <pre
                        ref={logBoxRef}
                        className="min-h-48 flex-1 overflow-auto rounded-box border border-base-300 bg-base-200/75 p-2.5 font-mono text-[11px] leading-relaxed whitespace-pre-wrap break-all text-base-content/85"
                      >
                        {logState?.content
                          ? `${logState.truncated ? '... (已截断，仅展示最近日志)\n' : ''}${logState.content}`
                          : logLoading
                            ? '正在加载日志…'
                            : '暂无日志输出（任务尚未启动或日志文件为空）。'}
                      </pre>
                    </div>
                  ) : activeTab === 'node' ? (
                    selectedNode ? (
                      <div className="space-y-3 text-xs">
                        <div className="space-y-1">
                          <div className="flex flex-wrap items-center justify-between gap-2">
                            <span className="font-mono font-semibold text-base-content">
                              {selectedNode.id}
                            </span>
                            <div className="flex items-center gap-1.5">
                              {selectedGateLabel ? (
                                <span className="badge badge-xs badge-ghost font-mono">{selectedGateLabel}</span>
                              ) : null}
                              <span className="badge badge-xs badge-ghost font-mono">
                                {selectedNode.role}
                              </span>
                              <span className={`badge badge-xs badge-soft font-mono ${
                                selectedNodeMergePending ? 'badge-warning' : 'badge-neutral'
                              }`}>
                                {selectedNodeMergePending ? '待合入' : selectedNode.status}
                              </span>
                            </div>
                          </div>
                          <div className="text-sm font-medium text-base-content">
                            {selectedNode.title}
                          </div>
                        </div>

                        {selectedNode.summary ? (
                          <div className="rounded-box bg-base-200/70 p-2.5">
                            <div className="text-[11px] font-medium text-base-content/55">
                              当前摘要
                            </div>
                            <p className="mt-1 whitespace-pre-wrap break-words text-xs text-base-content/85">
                              {selectedNode.summary}
                            </p>
                          </div>
                        ) : null}

                        {selectedNode.acceptance ? (
                          <div className="rounded-box bg-base-200/70 p-2.5">
                            <div className="text-[11px] font-medium text-base-content/55">
                              验收标准
                            </div>
                            <p className="mt-1 whitespace-pre-wrap break-words text-xs text-base-content/85">
                              {selectedNode.acceptance}
                            </p>
                          </div>
                        ) : null}

                        {selectedNode.verifyCommand ? (
                          <InfoRow
                            rowKey={`verify-${selectedNode.id}`}
                            label="校验命令 (verifySpec)"
                            value={selectedNode.verifyCommand}
                            copyValue={selectedNode.verifyCommand}
                            copiedKey={copiedKey}
                            onCopy={(k, l, v) => void handleCopy(k, l, v)}
                          />
                        ) : null}

                        {selectedNode.attempts && selectedNode.attempts.length > 0 ? (
                          <div className="space-y-2 rounded-box border border-warning/30 bg-warning/8 p-2.5">
                            <div className="flex items-center justify-between">
                              <span className="font-semibold text-warning">执行与重试记录</span>
                              <span className="badge badge-xs badge-soft badge-warning font-mono">
                                重试 {selectedNode.retryCount}/{selectedNode.maxRetries}
                              </span>
                            </div>
                            <div className="space-y-1.5">
                              {selectedNode.attempts.map(attempt => {
                                const isRunningAttempt = attempt.phaseState === 'started'
                                const isSuccessAttempt = attempt.outcome === 'success'
                                return (
                                  <div
                                    key={`${selectedNode.id}-${attempt.attempt}-${attempt.iteration}`}
                                    className="rounded bg-base-100/90 px-2.5 py-2 text-[11px]"
                                  >
                                    <div className="flex flex-wrap items-center justify-between gap-2">
                                      <span className="flex items-center gap-1.5 font-mono text-base-content/80">
                                        <span>第 {attempt.attempt} 次</span>
                                        {isRunningAttempt ? (
                                          <span className="badge badge-xs badge-soft badge-primary">
                                            执行中
                                          </span>
                                        ) : isSuccessAttempt ? (
                                          <span className="badge badge-xs badge-soft badge-success">
                                            通过
                                          </span>
                                        ) : (
                                          <span className="badge badge-xs badge-soft badge-warning">
                                            {attempt.failureLabel || attempt.outcome || attempt.phaseState}
                                          </span>
                                        )}
                                        {attempt.failureClass && attempt.failureClass !== 'none' ? (
                                          <span className="text-base-content/45">
                                            ({attempt.failureClass})
                                          </span>
                                        ) : null}
                                      </span>
                                      <span className="font-mono tabular-nums text-base-content/55">
                                        {attempt.elapsedMs > 0
                                          ? formatDurationMs(attempt.elapsedMs)
                                          : isRunningAttempt
                                            ? '进行中'
                                            : '—'}
                                      </span>
                                    </div>
                                    {attempt.reason ? (
                                      <p className="mt-1 whitespace-pre-wrap break-words text-base-content/75">
                                        {attempt.reason}
                                      </p>
                                    ) : null}
                                  </div>
                                )
                              })}
                            </div>
                          </div>
                        ) : null}
                      </div>
                    ) : (
                      <div className="py-8 text-center text-xs text-base-content/55">
                        点击左侧 DAG 节点查看明细
                      </div>
                    )
                  ) : (
                    <div className="space-y-2">
                      {integration ? (
                        <div className={`space-y-2 rounded-box border p-3 ${
                          mergePending ? 'border-warning/25 bg-warning/8' : 'border-error/25 bg-error/8'
                        }`}>
                          <div className="flex items-center justify-between gap-2">
                            <span className={`text-xs font-semibold ${integrationTextClass}`}>
                              {integration.summary}
                            </span>
                            <button
                              type="button"
                              className={`btn btn-xs btn-ghost shrink-0 ${
                                copiedKey === 'integrationError' ? 'text-success' : integrationTextClass
                              }`}
                              onClick={() =>
                                void handleCopy(
                                  'integrationError',
                                  '合入报错详情',
                                  integration.detail
                                )
                              }
                            >
                              {copiedKey === 'integrationError' ? '✓ 已复制' : '复制报错'}
                            </button>
                          </div>
                          {integrationFiles && integrationFiles.length > 0 ? (
                            <div className="flex flex-wrap items-center gap-1.5">
                              <span className="text-[11px] text-base-content/60">
                                {integration.status === 'conflict' ? '冲突文件' : '主工作区改动'}
                              </span>
                              {integrationFiles.map(file => (
                                <span
                                  key={file}
                                  className="badge badge-xs border-base-300 bg-base-100 font-mono text-[11px]"
                                >
                                  {file}
                                </span>
                              ))}
                            </div>
                          ) : null}
                          <pre className="max-h-36 overflow-auto rounded bg-base-100/90 p-2 font-mono text-[11px] leading-relaxed whitespace-pre-wrap break-all text-base-content/85">
                            {integration.detail}
                          </pre>
                        </div>
                      ) : null}
                      {mergePending && !integration ? (
                        <p className="rounded-box bg-warning/8 px-3 py-2 text-xs text-base-content">
                          {item.statusLine}
                        </p>
                      ) : null}

                      {item.originSessionId ? (
                        <InfoRow
                          rowKey="originSession"
                          label="来源会话"
                          value={item.originSessionId}
                          copyValue={item.originSessionId}
                          copyLabel="来源会话 ID"
                          copiedKey={copiedKey}
                          badge={
                            item.originClient ? (
                              <span className="badge badge-xs badge-ghost font-mono">
                                {item.originClient}
                              </span>
                            ) : null
                          }
                          extraAction={
                            conversationUri ? (
                              <button
                                type="button"
                                className={`btn btn-xs btn-ghost ${
                                  copiedKey === 'conversationUri'
                                    ? 'text-success'
                                    : 'text-primary/80 hover:text-primary'
                                }`}
                                onClick={() =>
                                  void handleCopy('conversationUri', '会话引用链接', conversationUri)
                                }
                              >
                                {copiedKey === 'conversationUri' ? '✓ 已复制' : '复制链接'}
                              </button>
                            ) : null
                          }
                          onCopy={(k, l, v) => void handleCopy(k, l, v)}
                        />
                      ) : null}

                      {item.originTranscriptPath ? (
                        <InfoRow
                          rowKey="originTranscript"
                          label="原会话记录文件"
                          value={item.originTranscriptPath}
                          copyValue={item.originTranscriptPath}
                          copiedKey={copiedKey}
                          onCopy={(k, l, v) => void handleCopy(k, l, v)}
                        />
                      ) : null}

                      {item.dependsOn && item.dependsOn.length > 0 ? (
                        <div className="space-y-1.5 rounded-box bg-base-200/70 px-3 py-2 text-xs">
                          <div className="text-[11px] font-medium text-base-content/55">
                            前置工单依赖 ({item.dependsOn.length})
                          </div>
                          {item.dependsOn.map(dep => (
                            <div
                              key={`${dep.workspacePath}::${dep.workItemId}`}
                              className="flex flex-wrap items-center justify-between gap-2 rounded bg-base-100/80 px-2 py-1"
                            >
                              <span className="min-w-0 truncate font-mono text-[11px]">
                                {dep.projectLabel}/{dep.workItemId}
                              </span>
                              <span
                                className={`badge badge-xs badge-soft shrink-0 ${
                                  dep.satisfied
                                    ? 'badge-success'
                                    : dep.failed
                                      ? 'badge-error'
                                      : 'badge-info'
                                }`}
                              >
                                {dep.satisfied
                                  ? dep.require === 'pushed'
                                    ? '已推送 ✓'
                                    : '已完成 ✓'
                                  : dep.reason || dep.status}
                              </span>
                            </div>
                          ))}
                        </div>
                      ) : null}

                      <InfoRow
                        rowKey="workItemId"
                        label="workItemId"
                        value={item.id}
                        copyValue={item.id}
                        copiedKey={copiedKey}
                        onCopy={(k, l, v) => void handleCopy(k, l, v)}
                      />
                      <InfoRow
                        rowKey="runId"
                        label="runId"
                        value={item.runId || '未启动'}
                        copyValue={item.runId}
                        copiedKey={copiedKey}
                        onCopy={(k, l, v) => void handleCopy(k, l, v)}
                      />
                      <InfoRow
                        rowKey="pid"
                        label="pid"
                        value={item.ownerPid ? String(item.ownerPid) : '无活跃进程'}
                        copyValue={item.ownerPid ? String(item.ownerPid) : undefined}
                        copiedKey={copiedKey}
                        badge={
                          item.liveProcess ? (
                            <span className="badge badge-xs badge-soft badge-success gap-1">
                              <span className="status status-xs status-success" />
                              运行中
                            </span>
                          ) : null
                        }
                        onCopy={(k, l, v) => void handleCopy(k, l, v)}
                      />
                      <InfoRow
                        rowKey="runSummary"
                        label="运行状态"
                        value={formatRunSummary(item)}
                        mono={false}
                        copiedKey={copiedKey}
                        onCopy={(k, l, v) => void handleCopy(k, l, v)}
                      />
                      <InfoRow
                        rowKey="workspacePath"
                        label="工作区路径"
                        value={item.workspacePath}
                        copyValue={item.workspacePath}
                        copiedKey={copiedKey}
                        onCopy={(k, l, v) => void handleCopy(k, l, v)}
                      />
                      {item.projectPath && item.projectPath !== item.workspacePath ? (
                        <InfoRow
                          rowKey="projectPath"
                          label="所属主仓库"
                          value={item.projectPath}
                          copyValue={item.projectPath}
                          copiedKey={copiedKey}
                          onCopy={(k, l, v) => void handleCopy(k, l, v)}
                        />
                      ) : null}
                      {item.worktreePath ? (
                        <InfoRow
                          rowKey="worktreePath"
                          label="Worktree 路径"
                          value={item.worktreePath}
                          copyValue={item.worktreePath}
                          copiedKey={copiedKey}
                          onCopy={(k, l, v) => void handleCopy(k, l, v)}
                        />
                      ) : null}
                      {item.commit ? (
                        <InfoRow
                          rowKey="commit"
                          label="提交记录"
                          value={
                            item.commit.message
                              ? `${item.commit.hash}\n${item.commit.message}`
                              : item.commit.hash
                          }
                          copyValue={item.commit.hash}
                          copyLabel="提交哈希"
                          copiedKey={copiedKey}
                          badge={
                            <span
                              className={`badge badge-xs badge-soft ${
                                !item.commit.integrated
                                  ? 'badge-warning'
                                  : item.commit.pushed
                                    ? 'badge-success'
                                    : 'badge-info'
                              }`}
                            >
                              {!item.commit.integrated
                                ? '待合入'
                                : item.commit.pushed
                                  ? '已推送'
                                  : '已提交待推送'}
                            </span>
                          }
                          onCopy={(k, l, v) => void handleCopy(k, l, v)}
                        />
                      ) : null}
                    </div>
                  )}
                </div>
              </div>
            </div>

            <div className="modal-action mt-3 flex shrink-0 items-center justify-between gap-2 border-t border-base-300 pt-3">
              <span className="text-xs text-success">{copiedHint ?? ''}</span>
              <div className="flex items-center gap-2">
                {mergePending ? (
                  <button
                    type="button"
                    className="btn btn-sm btn-warning btn-soft"
                    disabled={busy || item.liveProcess}
                    onClick={() => onAction(item, 'retry')}
                  >
                    {busy ? <span className="loading loading-spinner loading-xs" /> : null}
                    重试合入
                  </button>
                ) : null}
                <button
                  type="button"
                  className={`btn btn-sm btn-ghost ${copiedKey === 'summary' ? 'text-success' : ''}`}
                  onClick={() => void handleCopy('summary', '运行摘要', buildRuntimeSummary(item))}
                >
                  {copiedKey === 'summary' ? '✓ 已复制摘要' : '复制运行摘要'}
                </button>
                <form method="dialog">
                  <button type="submit" className="btn btn-sm btn-primary">
                    关闭
                  </button>
                </form>
              </div>
            </div>
          </>
        ) : null}
      </div>
      <form method="dialog" className="modal-backdrop">
        <button type="submit">close</button>
      </form>
    </dialog>
  )
})
