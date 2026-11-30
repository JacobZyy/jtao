export type ProgressState = 'running' | 'blocked' | 'paused' | 'idle' | 'done' | 'cancelled'

export type NodeStatus = 'pending' | 'active' | 'done' | 'blocked' | 'skipped' | 'failed'

export interface WorkspaceSummary {
  path: string
  label: string
  workItemCount: number
  error?: string
}

export interface OverviewCounts {
  total: number
  running: number
  blocked: number
  paused: number
  idle: number
  done: number
  cancelled: number
}

export interface NodeAttempt {
  attempt: number
  iteration: number
  phaseState: string
  outcome?: string
  failureClass?: string
  failureLabel?: string
  elapsedMs: number
  startedAt?: string
  finishedAt?: string
  reason?: string
}

export interface NodeProgress {
  id: string
  title: string
  role: string
  status: NodeStatus
  elapsedMs: number
  startedAt?: string
  retryCount: number
  maxRetries: number
  summary?: string
  lastFailureLabel?: string
  retryReason?: string
  attempts?: NodeAttempt[]
}

export interface WorkItemCommit {
  hash: string
  shortHash: string
  message?: string
  branch?: string
  integrated: boolean
  pushed: boolean
}

export type IntegrationBlockStatus = 'conflict' | 'dirty-primary' | 'blocked'

export interface WorkItemIntegration {
  status: IntegrationBlockStatus
  summary: string
  detail: string
  conflictFiles?: string[]
  dirtyFiles?: string[]
  targetBranch?: string
  commitHash?: string
  worktreePath?: string
}

export interface WorkItemProgress {
  id: string
  title: string
  workspacePath: string
  projectPath: string
  projectLabel: string
  isGitRepo: boolean
  canPush: boolean
  primaryBranch?: string
  primaryAhead?: number
  workItemStatus: string
  state: ProgressState
  runId?: string
  mode?: string
  provider?: string
  runStatus?: string
  liveProcess: boolean
  ownerPid?: number
  worktreePath?: string
  logPath?: string
  currentIteration?: number
  maxIterations?: number
  doneNodes: number
  totalNodes: number
  activeNodeId?: string
  activeStartedAt?: string
  totalElapsedMs: number
  statusLine: string
  commit?: WorkItemCommit
  integration?: WorkItemIntegration
  updatedAt: string
  nodes: NodeProgress[]
}

export interface OverviewSnapshot {
  generatedAt: string
  workspaces: WorkspaceSummary[]
  counts: OverviewCounts
  items: WorkItemProgress[]
}

export type WorkItemActionKind = 'pause' | 'resume' | 'retry' | 'start' | 'cancel' | 'push'

export interface PushWorktreeResult {
  primaryWorktree: string
  branch: string
  remote?: string
  alreadyUpToDate: boolean
  output?: string
}

export interface ScanResponse {
  discovered: number
  workspaces: string[]
}
