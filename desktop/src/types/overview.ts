export type ProgressState =
  | 'running'
  | 'waiting'
  | 'blocked'
  | 'merge_pending'
  | 'paused'
  | 'idle'
  | 'done'
  | 'cancelled'

export type NodeStatus = 'pending' | 'active' | 'done' | 'blocked' | 'skipped' | 'failed'

export type NodeKind = 'task' | 'phase' | 'merge_gate'

export interface WorkspaceSummary {
  path: string
  label: string
  workItemCount: number
  error?: string
}

export interface OverviewCounts {
  total: number
  running: number
  waiting: number
  blocked: number
  mergePending: number
  paused: number
  idle: number
  done: number
  cancelled: number
  archived: number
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
  nodeKind: NodeKind
  status: NodeStatus
  elapsedMs: number
  startedAt?: string
  retryCount: number
  maxRetries: number
  summary?: string
  acceptance?: string
  verifyCommand?: string
  lastFailureLabel?: string
  retryReason?: string
  attempts?: NodeAttempt[]
}

export interface WorkItemEdge {
  fromNodeId: string
  toNodeId: string
}

export interface WorkItemDepProgress {
  workspacePath: string
  projectPath: string
  projectLabel: string
  workItemId: string
  title?: string
  require: 'done' | 'pushed' | string
  status: string
  satisfied: boolean
  failed: boolean
  pushed: boolean
  reason?: string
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
  objective?: string
  workspacePath: string
  projectPath: string
  projectLabel: string
  originClient?: string
  originSessionId?: string
  originTranscriptPath?: string
  archived?: boolean
  archivedAt?: string
  isGitRepo: boolean
  canPush: boolean
  primaryBranch?: string
  primaryAhead?: number
  workItemStatus: string
  deliveryMode: 'merge_and_push' | 'branch_release' | 'local_only' | 'report_only'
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
  integrationNodeId?: string
  dependsOn?: WorkItemDepProgress[]
  updatedAt: string
  nodes: NodeProgress[]
  edges?: WorkItemEdge[]
}

export interface HostMemory {
  totalMB: number
  availablePct: number
  pressureLevel: 'normal' | 'warn' | 'critical' | ''
  supported: boolean
}

export interface ConcurrencyStatus {
  maxConcurrentRuns: number
  maxConcurrentPerWorkspace: number
  memoryGuardEnabled?: boolean
  minAvailableMemoryPct?: number
  hostMemory?: HostMemory
  activeRuns: number
  queuedRuns: number
  activeByWorkspace?: Record<string, number>
  configPath?: string
}

export interface OverviewSnapshot {
  generatedAt: string
  workspaces: WorkspaceSummary[]
  counts: OverviewCounts
  concurrency?: ConcurrencyStatus
  items: WorkItemProgress[]
}

export type WorkItemActionKind =
  | 'pause'
  | 'resume'
  | 'retry'
  | 'start'
  | 'start_now'
  | 'cancel'
  | 'push'
  | 'archive'
  | 'unarchive'

export interface PushWorktreeResult {
  primaryWorktree: string
  branch: string
  remote?: string
  alreadyUpToDate: boolean
  output?: string
}

export interface WorkItemLogResponse {
  logPath?: string
  content: string
  byteSize: number
  truncated: boolean
  liveProcess: boolean
  updatedAt?: string
}

export interface ScanResponse {
  discovered: number
  workspaces: string[]
}
