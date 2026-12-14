import type {
  ConcurrencyStatus,
  OverviewSnapshot,
  PushWorktreeResult,
  ScanResponse,
  WorkItemActionKind,
  WorkItemLogResponse,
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

function copyWithExecCommand(text: string): boolean {
  const textarea = document.createElement('textarea')
  textarea.value = text
  textarea.setAttribute('readonly', '')
  textarea.style.position = 'fixed'
  textarea.style.top = '0'
  textarea.style.left = '-9999px'
  textarea.style.opacity = '0'

  const container = document.querySelector('dialog[open]') ?? document.body
  container.appendChild(textarea)
  try {
    textarea.focus()
    textarea.select()
    textarea.setSelectionRange(0, text.length)
    return document.execCommand('copy')
  } finally {
    container.removeChild(textarea)
  }
}

export async function copyToClipboard(text: string): Promise<void> {
  if (isTauriRuntime()) {
    try {
      const { invoke } = await import('@tauri-apps/api/core')
      await invoke('copy_to_clipboard', { text })
      return
    } catch {
      // Fall through to browser clipboard strategies if native command fails.
    }
  }

  if (typeof navigator !== 'undefined' && navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
    try {
      await navigator.clipboard.writeText(text)
      return
    } catch {
      // Fall through to execCommand fallback for non-secure origins or strict webviews.
    }
  }

  if (copyWithExecCommand(text)) {
    return
  }

  throw new Error('当前环境不支持自动写入剪贴板')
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

export function fetchOverview(options?: { syncRemote?: boolean }): Promise<OverviewSnapshot> {
  const path = options?.syncRemote ? '/api/overview?syncRemote=1' : '/api/overview'
  return requestJson<OverviewSnapshot>(path)
}

export function fetchWorkItemLog(
  workspacePath: string,
  workItemId: string,
  tailBytes = 32768
): Promise<WorkItemLogResponse> {
  const params = new URLSearchParams({
    workspace: workspacePath,
    workItemId,
    tailBytes: String(tailBytes),
  })
  return requestJson<WorkItemLogResponse>(`/api/workitems/log?${params.toString()}`)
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
  if (action === 'start_now') {
    if (item.runId) {
      return requestJson('/api/workitems/resume', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          workspacePath: item.workspacePath,
          workItemId: item.id,
          runId: item.runId,
          ignoreDependencies: true,
          ignoreConcurrency: true,
        }),
      })
    }
    return requestJson('/api/workitems/start', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        workspacePath: item.workspacePath,
        workItemId: item.id,
        ignoreDependencies: true,
        ignoreConcurrency: true,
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
  if (action === 'archive' || action === 'unarchive') {
    return requestJson('/api/workitems/archive', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        workspacePath: item.workspacePath,
        workItemId: item.id,
        archived: action === 'archive',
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

export function updateConcurrencyConfig(input: {
  maxConcurrentRuns?: number
  maxConcurrentPerWorkspace?: number
  memoryGuardEnabled?: boolean
  minAvailableMemoryPct?: number
}): Promise<ConcurrencyStatus> {
  return requestJson<ConcurrencyStatus>('/api/config/concurrency', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  })
}
