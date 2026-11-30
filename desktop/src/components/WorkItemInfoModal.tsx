import { memo, useCallback, useEffect, useRef, useState } from 'react'
import type { ProgressState, WorkItemProgress } from '../types/overview'
import { formatDurationMs, formatRelativeTime } from '../utils/format'

const STATE_META: Record<ProgressState, { label: string; badgeClass: string }> = {
  running: { label: '执行中', badgeClass: 'badge-primary' },
  blocked: { label: '已阻塞', badgeClass: 'badge-error' },
  paused: { label: '已暂停', badgeClass: 'badge-warning' },
  idle: { label: '待开始', badgeClass: 'badge-ghost' },
  done: { label: '已完成', badgeClass: 'badge-success' },
  cancelled: { label: '已终止', badgeClass: 'badge-ghost' },
}

interface InfoRowProps {
  rowKey: string
  label: string
  value: string
  mono?: boolean
  copyValue?: string
  copyLabel?: string
  copiedKey: string | null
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
  badge,
  onCopy,
}: InfoRowProps) {
  const isCopied = copiedKey === rowKey
  return (
    <div className="flex items-start justify-between gap-3 rounded-box bg-base-200/70 px-3 py-2">
      <div className="min-w-0 flex-1 space-y-0.5">
        <div className="flex items-center gap-2 text-[11px] font-medium text-base-content/55">
          <span>{label}</span>
          {badge}
        </div>
        <div
          className={`whitespace-pre-line break-all text-xs text-base-content ${mono ? 'font-mono' : ''}`}
        >
          {value}
        </div>
      </div>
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
  )
}

function buildRuntimeSummary(item: WorkItemProgress): string {
  const lines = [
    `runId: ${item.runId || '-'}`,
    `workItemId: ${item.id}`,
    `pid: ${item.ownerPid ? String(item.ownerPid) : '-'}`,
  ]
  return lines.join('\n')
}

function formatRunSummary(item: WorkItemProgress): string {
  if (!item.mode) {
    return '尚未启动后台运行'
  }
  const parts = [item.provider ? `${item.mode.toUpperCase()} · ${item.provider}` : item.mode.toUpperCase()]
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
  onClose: () => void
  onCopy: (label: string, value: string) => Promise<boolean>
}

export const WorkItemInfoModal = memo(function WorkItemInfoModal({
  item,
  onClose,
  onCopy,
}: WorkItemInfoModalProps) {
  const dialogRef = useRef<HTMLDialogElement>(null)
  const [copiedKey, setCopiedKey] = useState<string | null>(null)
  const [copiedHint, setCopiedHint] = useState<string | null>(null)
  const hintTimerRef = useRef<number | null>(null)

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
    return () => {
      if (hintTimerRef.current !== null) {
        window.clearTimeout(hintTimerRef.current)
      }
    }
  }, [])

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
    [onCopy],
  )

  const stateMeta = item ? STATE_META[item.state] : null
  const retriedNodes = item
    ? item.nodes.filter(node => node.retryCount > 0 || (node.attempts && node.attempts.length > 1))
    : []
  const modalStateLabel =
    item && stateMeta
      ? item.state === 'blocked' && item.integration
        ? item.integration.status === 'conflict'
          ? '合入冲突'
          : '合入阻塞'
        : stateMeta.label
      : ''

  return (
    <dialog
      ref={dialogRef}
      id="workitem-info-modal"
      className="modal"
      onClose={onClose}
    >
      <div className="modal-box max-w-xl border border-base-300 bg-base-100 p-5">
        {item && stateMeta ? (
          <>
            <div className="flex items-start justify-between gap-3">
              <div className="min-w-0 space-y-1">
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="badge badge-xs badge-ghost font-mono">{item.projectLabel}</span>
                  <span className={`badge badge-xs badge-soft ${stateMeta.badgeClass}`}>
                    {modalStateLabel}
                  </span>
                  <span className="font-mono text-[11px] text-base-content/50">
                    更新于 {formatRelativeTime(item.updatedAt)}
                  </span>
                </div>
                <h3 className="text-base font-semibold leading-snug text-base-content">
                  {item.title}
                </h3>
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

            <div className="mt-4 max-h-[65vh] space-y-2 overflow-y-auto pr-0.5">
              {item.integration ? (
                <div className="rounded-box border border-error/25 bg-error/8 p-3 space-y-2">
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-xs font-semibold text-error">
                      {item.integration.summary}
                    </span>
                    <button
                      type="button"
                      className={`btn btn-xs btn-ghost shrink-0 ${
                        copiedKey === 'integrationError' ? 'text-success' : 'text-error'
                      }`}
                      onClick={() =>
                        void handleCopy('integrationError', '合入报错详情', item.integration!.detail)
                      }
                    >
                      {copiedKey === 'integrationError' ? '✓ 已复制' : '复制报错'}
                    </button>
                  </div>
                  {item.integration.conflictFiles && item.integration.conflictFiles.length > 0 ? (
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="text-[11px] text-base-content/60">冲突文件：</span>
                      {item.integration.conflictFiles.map(file => (
                        <span
                          key={file}
                          className="badge badge-xs border-error/20 bg-base-100 font-mono text-[11px]"
                        >
                          {file}
                        </span>
                      ))}
                    </div>
                  ) : null}
                  {item.integration.dirtyFiles && item.integration.dirtyFiles.length > 0 ? (
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="text-[11px] text-base-content/60">未提交改动：</span>
                      {item.integration.dirtyFiles.map(file => (
                        <span
                          key={file}
                          className="badge badge-xs border-error/20 bg-base-100 font-mono text-[11px]"
                        >
                          {file}
                        </span>
                      ))}
                    </div>
                  ) : null}
                  <pre className="max-h-40 overflow-auto rounded bg-base-100/90 p-2 font-mono text-[11px] leading-relaxed whitespace-pre-wrap break-all text-base-content/85">
                    {item.integration.detail}
                  </pre>
                </div>
              ) : null}
              {retriedNodes.length > 0 ? (
                <div className="space-y-2 rounded-box border border-warning/30 bg-warning/8 p-3">
                  <div className="text-xs font-semibold text-warning">节点重试记录</div>
                  <div className="space-y-2">
                    {retriedNodes.map(node => (
                      <div key={node.id} className="space-y-1.5 rounded bg-base-100/85 p-2.5 text-xs">
                        <div className="flex flex-wrap items-center justify-between gap-2">
                          <span className="min-w-0 truncate font-mono font-medium text-base-content">
                            {node.id}
                          </span>
                          <span className="badge badge-xs badge-soft badge-warning shrink-0 font-mono">
                            重试 {node.retryCount}/{node.maxRetries}
                          </span>
                        </div>
                        {node.attempts && node.attempts.length > 0 ? (
                          <div className="space-y-1.5">
                            {node.attempts.map(attempt => {
                              const isRunningAttempt = attempt.phaseState === 'started'
                              const isSuccessAttempt = attempt.outcome === 'success'
                              return (
                                <div
                                  key={`${node.id}-${attempt.attempt}-${attempt.iteration}`}
                                  className="rounded bg-base-200/70 px-2.5 py-1.5 text-[11px]"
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
                        ) : node.retryReason ? (
                          <p className="whitespace-pre-wrap break-words text-[11px] text-base-content/75">
                            {node.lastFailureLabel ? `[${node.lastFailureLabel}] ` : ''}
                            {node.retryReason}
                          </p>
                        ) : null}
                      </div>
                    ))}
                  </div>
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
                      <span className="status status-xs status-success" aria-hidden="true" />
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
              {item.logPath ? (
                <InfoRow
                  rowKey="logPath"
                  label="运行日志"
                  value={item.logPath}
                  copyValue={item.logPath}
                  copiedKey={copiedKey}
                  onCopy={(k, l, v) => void handleCopy(k, l, v)}
                />
              ) : null}
              {item.primaryBranch ? (
                <InfoRow
                  rowKey="primaryBranch"
                  label="主分支"
                  value={
                    item.primaryAhead && item.primaryAhead > 0
                      ? `${item.primaryBranch}（领先远端 ${item.primaryAhead} 个提交）`
                      : item.primaryBranch
                  }
                  copyValue={item.primaryBranch}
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

            <div className="modal-action mt-4 flex items-center justify-between gap-2">
              <span className="text-xs text-success">{copiedHint ?? ''}</span>
              <div className="flex items-center gap-2">
                <button
                  type="button"
                  className={`btn btn-sm btn-ghost ${
                    copiedKey === 'summary' ? 'text-success' : ''
                  }`}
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
