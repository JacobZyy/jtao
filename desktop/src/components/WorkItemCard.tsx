import { memo, useEffect, useRef, useState } from 'react'
import type {
  IntegrationBlockStatus,
  NodeStatus,
  ProgressState,
  WorkItemActionKind,
  WorkItemProgress,
} from '../types/overview'
import { formatDurationMs, formatRelativeTime } from '../utils/format'
import { LiveElapsed } from './LiveElapsed'

interface StateVisual {
  label: string
  badgeClass: string
  statusClass: string
  pulse: boolean
}

const STATE_VISUALS: Record<ProgressState, StateVisual> = {
  running: {
    label: '执行中',
    badgeClass: 'badge-primary',
    statusClass: 'status-success',
    pulse: true,
  },
  waiting: {
    label: '等待依赖',
    badgeClass: 'badge-info',
    statusClass: 'status-info',
    pulse: true,
  },
  blocked: {
    label: '已阻塞',
    badgeClass: 'badge-error',
    statusClass: 'status-error',
    pulse: false,
  },
  merge_pending: {
    label: '待合入',
    badgeClass: 'badge-warning',
    statusClass: 'status-warning',
    pulse: false,
  },
  paused: {
    label: '已暂停',
    badgeClass: 'badge-warning',
    statusClass: 'status-warning',
    pulse: false,
  },
  idle: {
    label: '待开始',
    badgeClass: 'badge-ghost',
    statusClass: 'status-neutral',
    pulse: false,
  },
  done: {
    label: '已完成',
    badgeClass: 'badge-success',
    statusClass: 'status-success',
    pulse: false,
  },
  cancelled: {
    label: '已终止',
    badgeClass: 'badge-ghost',
    statusClass: 'status-neutral',
    pulse: false,
  },
}

const INTEGRATION_META: Record<
  IntegrationBlockStatus,
  { badgeLabel: string; bannerTitle: string; hint: string }
> = {
  conflict: {
    badgeLabel: '合入冲突',
    bannerTitle: '合入阻塞 · Rebase 冲突',
    hint: 'Worktree 提交已保留，解决冲突后点击「重试合入」即可合入主分支。',
  },
  'dirty-primary': {
    badgeLabel: '合入阻塞',
    bannerTitle: '合入阻塞 · 主工作区有未提交改动',
    hint: '请先提交或清理主工作区的未提交改动，再点击「重试合入」。',
  },
  blocked: {
    badgeLabel: '合入阻塞',
    bannerTitle: '合入阻塞',
    hint: 'Worktree 提交已保留，排查处理后可点击「重试合入」。',
  },
}

interface NodeVisual {
  glyph: string
  segmentClass: string
  glyphClass: string
}

const NODE_VISUALS: Record<NodeStatus, NodeVisual> = {
  done: { glyph: '✓', segmentClass: 'bg-success', glyphClass: 'text-success' },
  active: { glyph: '●', segmentClass: 'bg-primary', glyphClass: 'text-primary' },
  blocked: { glyph: '✕', segmentClass: 'bg-error', glyphClass: 'text-error' },
  failed: { glyph: '✕', segmentClass: 'bg-error', glyphClass: 'text-error' },
  skipped: { glyph: '–', segmentClass: 'bg-base-300', glyphClass: 'text-base-content/50' },
  pending: { glyph: '○', segmentClass: 'bg-base-300', glyphClass: 'text-base-content/40' },
}

interface ActionSpec {
  kind: WorkItemActionKind
  label: string
  btnClass: string
}

function actionForItem(item: WorkItemProgress): ActionSpec | null {
  switch (item.state) {
    case 'running':
      return { kind: 'pause', label: '暂停', btnClass: 'btn-warning btn-soft' }
    case 'waiting':
      return { kind: 'start_now', label: '立即执行', btnClass: 'btn-info btn-soft' }
    case 'paused':
      return { kind: 'resume', label: '继续', btnClass: 'btn-primary btn-soft' }
    case 'merge_pending':
      return { kind: 'retry', label: '重试合入', btnClass: 'btn-warning btn-soft' }
    case 'blocked':
      return {
        kind: 'retry',
        label: item.integration ? '重试合入' : '继续重试',
        btnClass: 'btn-error btn-soft',
      }
    case 'idle':
      return { kind: 'start', label: '启动', btnClass: 'btn-soft' }
    default:
      return null
  }
}

function formatModeLabel(item: WorkItemProgress): string {
  if (!item.mode) {
    return '未启动'
  }
  return item.provider ? `${item.mode.toUpperCase()} · ${item.provider}` : item.mode.toUpperCase()
}

interface WorkItemCardProps {
  item: WorkItemProgress
  expanded: boolean
  busy: boolean
  onToggleExpand: (workspacePath: string, workItemId: string) => void
  onAction: (item: WorkItemProgress, action: WorkItemActionKind) => void
  onInspect: (item: WorkItemProgress) => void
  onCopyText: (label: string, value: string) => Promise<boolean>
}

export const WorkItemCard = memo(function WorkItemCard({
  item,
  expanded,
  busy,
  onToggleExpand,
  onAction,
  onInspect,
  onCopyText,
}: WorkItemCardProps) {
  const [confirmCancel, setConfirmCancel] = useState(false)
  const [copiedTarget, setCopiedTarget] = useState<'workItemId' | 'commit' | 'worktree' | null>(null)
  const copyTimerRef = useRef<number | null>(null)
  const visual = STATE_VISUALS[item.state]
  const integrationMeta = item.integration ? INTEGRATION_META[item.integration.status] : null
  const badgeLabel =
    item.state === 'blocked' && integrationMeta ? integrationMeta.badgeLabel : visual.label
  const action = actionForItem(item)
  const mergePending = item.state === 'merge_pending'
  const integrationTextClass = mergePending ? 'text-warning' : 'text-error'
  const canCancel = item.state !== 'done' && item.state !== 'cancelled'
  const isTerminal = item.state === 'done' || item.state === 'cancelled'

  useEffect(() => {
    return () => {
      if (copyTimerRef.current !== null) {
        window.clearTimeout(copyTimerRef.current)
      }
    }
  }, [])

  async function triggerCopy(target: 'workItemId' | 'commit' | 'worktree', label: string, value: string) {
    const ok = await onCopyText(label, value)
    if (!ok) {
      return
    }
    setCopiedTarget(target)
    if (copyTimerRef.current !== null) {
      window.clearTimeout(copyTimerRef.current)
    }
    copyTimerRef.current = window.setTimeout(() => {
      setCopiedTarget(null)
    }, 1600)
  }

  useEffect(() => {
    if (!confirmCancel) {
      return
    }
    const timer = window.setTimeout(() => {
      setConfirmCancel(false)
    }, 4500)
    return () => {
      window.clearTimeout(timer)
    }
  }, [confirmCancel])

  useEffect(() => {
    if (!canCancel) {
      setConfirmCancel(false)
    }
  }, [canCancel])

  function handleCardClick() {
    onToggleExpand(item.workspacePath, item.id)
  }

  function handleCardKeyDown(event: React.KeyboardEvent<HTMLElement>) {
    if (event.target !== event.currentTarget) {
      return
    }
    if (event.key === 'Enter' || event.key === ' ') {
      event.preventDefault()
      onToggleExpand(item.workspacePath, item.id)
    }
  }

  const integrationFiles =
    item.integration?.conflictFiles && item.integration.conflictFiles.length > 0
      ? { label: '冲突文件', files: item.integration.conflictFiles }
      : item.integration?.dirtyFiles && item.integration.dirtyFiles.length > 0
        ? { label: '主工作区改动', files: item.integration.dirtyFiles }
        : null

  return (
    <article
      className={`card card-border bg-base-100 cursor-pointer transition-colors hover:border-base-content/25 ${
        expanded ? 'border-primary/45' : 'border-base-300'
      }`}
      tabIndex={0}
      onClick={handleCardClick}
      onKeyDown={handleCardKeyDown}
    >
      <div className="card-body gap-2.5 p-4">
        <div className="flex flex-col gap-2 sm:flex-row sm:items-start sm:justify-between">
          <div className="min-w-0 flex-1" title={`${item.id} (${item.workspacePath})`}>
            <div className="flex min-w-0 items-center gap-2">
              {visual.pulse ? (
                <span className="inline-grid shrink-0 *:[grid-area:1/1]" aria-hidden="true">
                  <span className={`status status-sm ${visual.statusClass} animate-ping`} />
                  <span className={`status status-sm ${visual.statusClass}`} />
                </span>
              ) : (
                <span className={`status status-sm shrink-0 ${visual.statusClass}`} aria-hidden="true" />
              )}

              <span className="badge badge-sm badge-ghost shrink-0 font-mono text-xs">
                {item.projectLabel}
              </span>
              <h2 className="truncate text-sm font-medium text-base-content">{item.title}</h2>
            </div>

            <div className="mt-0.5 flex min-w-0 items-center pl-4">
              <button
                type="button"
                className={`group -mx-1 inline-flex max-w-full cursor-pointer items-center gap-1 rounded px-1 py-0.5 font-mono text-xs transition-colors hover:bg-base-200 ${
                  copiedTarget === 'workItemId'
                    ? 'text-success'
                    : 'text-base-content/55 hover:text-base-content'
                }`}
                title={`点击复制 workItemId：${item.id}`}
                onClick={event => {
                  event.stopPropagation()
                  void triggerCopy('workItemId', 'workItemId', item.id)
                }}
              >
                <span className="truncate">{item.id}</span>
                {copiedTarget === 'workItemId' ? (
                  <span className="shrink-0 text-[11px] font-medium">✓ 已复制</span>
                ) : (
                  <svg
                    viewBox="0 0 16 16"
                    fill="none"
                    stroke="currentColor"
                    strokeWidth="1.4"
                    className="h-3 w-3 shrink-0 opacity-45 transition-opacity group-hover:opacity-100"
                    aria-hidden="true"
                  >
                    <rect x="5.5" y="5.5" width="8" height="8" rx="1.5" />
                    <path d="M10.5 5.5V3.5A1.5 1.5 0 0 0 9 2H3.5A1.5 1.5 0 0 0 2 3.5V9a1.5 1.5 0 0 0 1.5 1.5h2" />
                  </svg>
                )}
              </button>
            </div>
          </div>

          <div className="flex shrink-0 flex-wrap items-center gap-2">
            <span className="font-mono text-xs text-base-content/55">{formatModeLabel(item)}</span>
            <span className={`badge badge-sm badge-soft ${visual.badgeClass}`}>{badgeLabel}</span>
            <span className="min-w-9 text-right font-mono text-xs font-semibold tabular-nums">
              {item.doneNodes}/{item.totalNodes}
            </span>
            {action && !confirmCancel ? (
              <button
                type="button"
                disabled={busy || (mergePending && item.liveProcess)}
                className={`btn btn-xs ${action.btnClass}`}
                onClick={event => {
                  event.stopPropagation()
                  onAction(item, action.kind)
                }}
              >
                {busy ? <span className="loading loading-spinner loading-xs" /> : null}
                <span>{action.label}</span>
              </button>
            ) : null}
            {canCancel ? (
              confirmCancel ? (
                <span className="inline-flex items-center gap-1">
                  <button
                    type="button"
                    disabled={busy}
                    className="btn btn-xs btn-error btn-soft"
                    onClick={event => {
                      event.stopPropagation()
                      setConfirmCancel(false)
                      onAction(item, 'cancel')
                    }}
                  >
                    {busy ? <span className="loading loading-spinner loading-xs" /> : null}
                    <span>确认终止</span>
                  </button>
                  <button
                    type="button"
                    disabled={busy}
                    className="btn btn-xs btn-ghost"
                    onClick={event => {
                      event.stopPropagation()
                      setConfirmCancel(false)
                    }}
                  >
                    取消
                  </button>
                </span>
              ) : (
                <button
                  type="button"
                  disabled={busy}
                  className="btn btn-xs btn-ghost text-base-content/55 hover:text-error"
                  onClick={event => {
                    event.stopPropagation()
                    setConfirmCancel(true)
                  }}
                >
                  终止
                </button>
              )
            ) : null}
            {item.canPush && !confirmCancel ? (
              <button
                type="button"
                disabled={busy}
                title={
                  item.primaryBranch
                    ? `推送主 worktree 分支 ${item.primaryBranch}${
                        item.primaryAhead && item.primaryAhead > 0 ? `（待推送 ${item.primaryAhead} 个提交）` : ''
                      }`
                    : '推送主 worktree 当前分支到远端 (git push)'
                }
                className="btn btn-xs btn-info btn-soft"
                onClick={event => {
                  event.stopPropagation()
                  onAction(item, 'push')
                }}
              >
                {busy ? <span className="loading loading-spinner loading-xs" /> : null}
                <span>推送</span>
              </button>
            ) : null}
            {isTerminal && !confirmCancel ? (
              <button
                type="button"
                disabled={busy}
                className="btn btn-xs btn-ghost text-base-content/55 hover:text-base-content"
                title={item.archived ? '移出归档，恢复到主看板' : '归档此终态工单'}
                onClick={event => {
                  event.stopPropagation()
                  onAction(item, item.archived ? 'unarchive' : 'archive')
                }}
              >
                {item.archived ? '取消归档' : '归档'}
              </button>
            ) : null}
            {!confirmCancel ? (
              <button
                type="button"
                className="btn btn-xs btn-ghost text-base-content/60 hover:text-base-content"
                title="查看任务有向图、实时日志与运行信息"
                onClick={event => {
                  event.stopPropagation()
                  onInspect(item)
                }}
              >
                详情
              </button>
            ) : null}
          </div>
        </div>

        <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:gap-3">
          <div
            className="flex w-full shrink-0 items-center gap-1 sm:w-44"
            aria-label={`节点进度 ${item.doneNodes}/${item.totalNodes}`}
          >
            {item.nodes.map(node => {
              const nodeVis = NODE_VISUALS[node.status]
              const isLiveNode = node.status === 'active' && item.liveProcess
              return (
                <span
                  key={node.id}
                  title={`${node.id}: ${node.title} (${node.status})`}
                  className={`h-1.5 flex-1 rounded-full ${nodeVis.segmentClass} ${
                    isLiveNode ? 'animate-pulse' : ''
                  }`}
                />
              )
            })}
          </div>

          <div className="flex min-w-0 flex-1 items-center gap-1.5 text-xs text-base-content/65">
            <span className="truncate" title={item.statusLine}>
              {item.statusLine}
            </span>
            {item.state === 'running' && item.activeStartedAt ? (
              <span className="shrink-0 text-base-content/55">
                · <LiveElapsed startedAt={item.activeStartedAt} active prefix="已跑 " />
              </span>
            ) : item.state === 'done' && item.totalElapsedMs > 0 ? (
              <span className="shrink-0 font-mono tabular-nums text-base-content/55">
                · 总耗时 {formatDurationMs(item.totalElapsedMs)}
              </span>
            ) : null}
          </div>

          <span className="shrink-0 font-mono text-xs tabular-nums text-base-content/50">
            {formatRelativeTime(item.updatedAt)}
          </span>
        </div>

        {item.dependsOn && item.dependsOn.length > 0 && item.state !== 'done' ? (
          <div className="flex flex-wrap items-center gap-1.5 text-[11px] text-base-content/65">
            <span className="shrink-0 text-base-content/50">前置依赖：</span>
            {item.dependsOn.map(dep => (
              <span
                key={`${dep.workspacePath}::${dep.workItemId}`}
                className={`badge badge-xs badge-soft font-mono ${
                  dep.satisfied
                    ? 'badge-success'
                    : dep.failed
                      ? 'badge-error'
                      : 'badge-info'
                }`}
                title={`${dep.projectLabel}/${dep.workItemId} (${dep.reason || dep.status})`}
              >
                {dep.projectLabel}/{dep.workItemId}
                {dep.require === 'pushed' ? ' · 需推送' : ''}
                {dep.satisfied ? ' ✓' : ''}
              </span>
            ))}
          </div>
        ) : null}

        {item.integration && integrationMeta ? (
          <div
            role="alert"
            className={`rounded-box border px-3 py-2 text-xs text-base-content ${
              mergePending ? 'border-warning/25 bg-warning/8' : 'border-error/25 bg-error/8'
            }`}
            onClick={event => event.stopPropagation()}
          >
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex min-w-0 flex-wrap items-center gap-1.5">
                <span className={`font-semibold ${integrationTextClass}`}>{integrationMeta.bannerTitle}</span>
                {item.integration.targetBranch ? (
                  <span className="badge badge-xs badge-ghost font-mono">
                    {item.integration.targetBranch}
                  </span>
                ) : null}
              </div>
              <div className="flex shrink-0 items-center gap-1">
                {item.integration.worktreePath ? (
                  <button
                    type="button"
                    className={`btn btn-xs btn-ghost h-6 min-h-6 px-2 text-[11px] ${
                      copiedTarget === 'worktree' ? 'text-success' : ''
                    }`}
                    onClick={() =>
                      void triggerCopy('worktree', 'Worktree 路径', item.integration!.worktreePath!)
                    }
                  >
                    {copiedTarget === 'worktree' ? '✓ 已复制' : '复制 Worktree 路径'}
                  </button>
                ) : null}
                <button
                  type="button"
                  className={`btn btn-xs btn-ghost h-6 min-h-6 px-2 text-[11px] ${integrationTextClass}`}
                  onClick={() => onInspect(item)}
                >
                  查看报错详情
                </button>
              </div>
            </div>

            <p className="mt-1 text-base-content/75">{integrationMeta.hint}</p>

            {integrationFiles ? (
              <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
                <span className="text-[11px] text-base-content/60">{integrationFiles.label}：</span>
                {integrationFiles.files.map(file => (
                  <span
                    key={file}
                    className="badge badge-xs border-base-300 bg-base-100 font-mono text-[11px] text-base-content/85"
                  >
                    {file}
                  </span>
                ))}
              </div>
            ) : null}
          </div>
        ) : null}

        {item.commit ? (
          <div
            className="flex min-w-0 items-center gap-2 text-xs text-base-content/75"
            title={`${item.commit.hash}${item.commit.message ? `\n${item.commit.message}` : ''}`}
          >
            <button
              type="button"
              className={`badge badge-xs badge-soft shrink-0 cursor-pointer gap-1 font-mono ${
                copiedTarget === 'commit'
                  ? 'badge-success'
                  : !item.commit.integrated
                    ? 'badge-warning'
                    : item.commit.pushed
                      ? 'badge-success'
                      : 'badge-info'
              }`}
              title={`点击复制完整提交哈希：${item.commit.hash}`}
              onClick={event => {
                event.stopPropagation()
                void triggerCopy('commit', `提交哈希 ${item.commit!.shortHash}`, item.commit!.hash)
              }}
            >
              {copiedTarget === 'commit' ? (
                <span>✓ 已复制 {item.commit.shortHash}</span>
              ) : (
                <>
                  <span>
                    {!item.commit.integrated ? '待合入' : item.commit.pushed ? '已推送' : '已提交待推送'}
                  </span>
                  <span>{item.commit.shortHash}</span>
                </>
              )}
            </button>
            {item.commit.branch ? (
              <span className="shrink-0 font-mono text-base-content/50">
                {item.commit.branch}
              </span>
            ) : null}
            {item.commit.message ? (
              <span className="truncate text-base-content/70">{item.commit.message}</span>
            ) : null}
          </div>
        ) : null}

        {expanded && item.nodes.length > 0 ? (
          <div className="mt-1 grid grid-cols-1 gap-x-5 gap-y-2 border-t border-base-300 pt-3 sm:grid-cols-2">
            {item.nodes.map(node => {
              const nodeVis = NODE_VISUALS[node.status]
              const isLiveNode = node.status === 'active' && Boolean(node.startedAt) && item.liveProcess
              const retryTooltip = node.retryReason
                ? `第 ${node.retryCount} 次重试（上限 ${node.maxRetries} 次）\n上次原因：${
                    node.lastFailureLabel ? `[${node.lastFailureLabel}] ` : ''
                  }${node.retryReason}\n点击查看每次尝试详情`
                : `第 ${node.retryCount} 次重试（上限 ${node.maxRetries} 次），点击查看详情`
              return (
                <div key={node.id} className="min-w-0 space-y-0.5 text-xs">
                  <div
                    className="flex min-w-0 items-center justify-between gap-2"
                    title={node.summary || node.title}
                  >
                    <span className="flex min-w-0 items-center gap-1.5">
                      <span className={`w-3 shrink-0 text-center font-mono ${nodeVis.glyphClass}`}>
                        {nodeVis.glyph}
                      </span>
                      <span className="shrink-0 font-mono text-base-content/50">{node.id}</span>
                      <span
                        className={`truncate ${
                          node.status === 'pending' ? 'text-base-content/55' : 'text-base-content'
                        }`}
                      >
                        {node.title}
                      </span>
                    </span>
                    <span className="flex shrink-0 items-center gap-1.5 font-mono tabular-nums text-base-content/55">
                      {node.retryCount > 0 ? (
                        <button
                          type="button"
                          className="badge badge-xs badge-soft badge-warning cursor-pointer font-mono"
                          title={retryTooltip}
                          onClick={event => {
                            event.stopPropagation()
                            onInspect(item)
                          }}
                        >
                          重试 {node.retryCount}/{node.maxRetries}
                        </button>
                      ) : null}
                      <span
                        title={
                          node.retryCount > 0
                            ? '该节点所有尝试的累计耗时（点击「重试」查看各次明细）'
                            : undefined
                        }
                      >
                        <LiveElapsed
                          startedAt={node.startedAt}
                          baseElapsedMs={node.elapsedMs}
                          active={isLiveNode}
                        />
                      </span>
                    </span>
                  </div>
                  {node.retryCount > 0 && (node.lastFailureLabel || node.retryReason) ? (
                    <button
                      type="button"
                      className="flex w-full cursor-pointer items-center gap-1 pl-4.5 text-left text-[11px] text-warning/85 hover:text-warning"
                      title={retryTooltip}
                      onClick={event => {
                        event.stopPropagation()
                        onInspect(item)
                      }}
                    >
                      <span className="shrink-0">↳</span>
                      <span className="truncate">
                        {node.lastFailureLabel ? `${node.lastFailureLabel}：` : '上次重试：'}
                        {node.retryReason || '点击查看详情'}
                      </span>
                    </button>
                  ) : null}
                </div>
              )
            })}
          </div>
        ) : null}
      </div>
    </article>
  )
})
