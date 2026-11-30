import type {
  OverviewSnapshot,
  PushWorktreeResult,
  ScanResponse,
  WorkItemActionKind,
  WorkItemProgress,
} from '../types/overview'

let cachedOriginPromise: Promise<string> | null = null

export function isTauriRuntime(): boolean {
  return typeof window !== 'undefined' && '__TAURI_INTERNALS__' in window
}

export function resolveBackendOrigin(): Promise<string> {
  if (cachedOriginPromise) {
    return cachedOriginPromise
  }
  if (!isTauriRuntime()) {
    cachedOriginPromise = Promise.resolve('')
    return cachedOriginPromise
  }
  cachedOriginPromise = import('@tauri-apps/api/core')
    .then(({ invoke }) => invoke<string>('get_backend_url'))
    .then(url => url.replace(/\/+$/, ''))
  return cachedOriginPromise
}

export async function pickScanDirectory(): Promise<string | null> {
  if (!isTauriRuntime()) {
    return null
  }
  const { invoke } = await import('@tauri-apps/api/core')
  return invoke<string | null>('pick_scan_directory')
}

async function apiUrl(path: string): Promise<string> {
  const origin = await resolveBackendOrigin()
  return `${origin}${path}`
}

async function requestJson<T>(path: string, init?: RequestInit): Promise<T> {
  const url = await apiUrl(path)
  const response = await fetch(url, init)
  const payload = await response.json().catch(() => null)
  if (!response.ok) {
    const message =
      payload && typeof payload === 'object' && 'error' in payload && typeof payload.error === 'string'
        ? payload.error
        : `请求失败 (${response.status})`
    throw new Error(message)
  }
  return payload as T
}

export function fetchOverview(): Promise<OverviewSnapshot> {
  return requestJson<OverviewSnapshot>('/api/overview')
}

export function performWorkItemAction(item: WorkItemProgress, action: WorkItemActionKind): Promise<unknown> {
  if (action === 'pause') {
    return requestJson('/api/workitems/stop', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        workspacePath: item.workspacePath,
        workItemId: item.id,
        runId: item.runId,
        reason: 'ui-pause',
        immediate: true,
      }),
    })
  }
  if (action === 'start') {
    return requestJson('/api/workitems/start', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        workspacePath: item.workspacePath,
        workItemId: item.id,
      }),
    })
  }
  if (action === 'cancel') {
    return requestJson('/api/workitems/cancel', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        workspacePath: item.workspacePath,
        workItemId: item.id,
        runId: item.runId,
        reason: 'ui-cancelled',
      }),
    })
  }
  if (action === 'push') {
    return requestJson<PushWorktreeResult>('/api/workitems/push', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        workspacePath: item.workspacePath,
        workItemId: item.id,
      }),
    })
  }
  return requestJson('/api/workitems/resume', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      workspacePath: item.workspacePath,
      workItemId: item.id,
      runId: item.runId,
      force: action === 'retry',
    }),
  })
}

export function scanWorkspaces(rootDir: string): Promise<ScanResponse> {
  return requestJson<ScanResponse>('/api/workspaces/scan', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ rootDir }),
  })
}
