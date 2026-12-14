import type { WorkItemProgress } from '../types/overview'

export function isPendingPush(item: WorkItemProgress): boolean {
  return item.deliveryMode !== 'local_only' &&
    (item.canPush || Boolean(item.commit?.integrated && !item.commit.pushed))
}

export function commitBadge(item: WorkItemProgress) {
  if (!item.commit) return null
  if (!item.commit.integrated) return { label: '待合入', badgeClass: 'badge-warning' }
  if (item.commit.pushed) return { label: '已推送', badgeClass: 'badge-success' }
  return isPendingPush(item)
    ? { label: '已提交待推送', badgeClass: 'badge-info' }
    : { label: '已合入本地', badgeClass: 'badge-success' }
}

export function workItemKey(workspacePath: string, workItemId: string): string {
  return `${workspacePath}::${workItemId}`
}

export function formatDurationMs(ms: number): string {
  if (!ms || ms < 0) {
    return '—'
  }
  const totalSec = Math.floor(ms / 1000)
  const hours = Math.floor(totalSec / 3600)
  const mins = Math.floor((totalSec % 3600) / 60)
  const secs = totalSec % 60
  if (hours > 0) {
    return `${hours}:${String(mins).padStart(2, '0')}:${String(secs).padStart(2, '0')}`
  }
  return `${String(mins).padStart(2, '0')}:${String(secs).padStart(2, '0')}`
}

export function computeLiveElapsedMs(startedAt: string | undefined, baseElapsedMs: number, nowMs: number): number {
  const base = baseElapsedMs > 0 ? baseElapsedMs : 0
  if (!startedAt) {
    return base
  }
  const startedMs = Date.parse(startedAt)
  if (Number.isNaN(startedMs)) {
    return base
  }
  return base + Math.max(0, nowMs - startedMs)
}

export function formatRelativeTime(iso: string): string {
  if (!iso) {
    return ''
  }
  const ts = Date.parse(iso)
  if (Number.isNaN(ts)) {
    return ''
  }
  const diffSec = Math.max(0, Math.floor((Date.now() - ts) / 1000))
  if (diffSec < 45) {
    return '刚刚'
  }
  if (diffSec < 3600) {
    return `${Math.floor(diffSec / 60)} 分钟前`
  }
  if (diffSec < 86400) {
    return `${Math.floor(diffSec / 3600)} 小时前`
  }
  const d = new Date(ts)
  const month = String(d.getMonth() + 1).padStart(2, '0')
  const day = String(d.getDate()).padStart(2, '0')
  const hh = String(d.getHours()).padStart(2, '0')
  const mm = String(d.getMinutes()).padStart(2, '0')
  return `${month}-${day} ${hh}:${mm}`
}
