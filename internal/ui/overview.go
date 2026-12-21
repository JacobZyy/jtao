package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/JacobZyy/jtao/internal/deploy"
	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

// ProgressState classifies a WorkItem's top-level progress for the global overview.
type ProgressState string

const (
	StateRunning      ProgressState = "running"
	StateWaiting      ProgressState = "waiting"
	StateBlocked      ProgressState = "blocked"
	StateMergePending ProgressState = "merge_pending"
	StatePaused       ProgressState = "paused"
	StateIdle         ProgressState = "idle"
	StateDone         ProgressState = "done"
	StateCancelled    ProgressState = "cancelled"
)

// OverviewSnapshot is the read-only global progress view across registered workspaces.
type OverviewSnapshot struct {
	WorktreeHealth runner.WorktreeHealth        `json:"worktreeHealth"`
	GeneratedAt    string                       `json:"generatedAt"`
	Workspaces     []WorkspaceSummary           `json:"workspaces"`
	Counts         OverviewCounts               `json:"counts"`
	Concurrency    *scheduler.ConcurrencyStatus `json:"concurrency,omitempty"`
	DeployTargets  []deploy.TargetStatus        `json:"deployTargets,omitempty"`
	Items          []WorkItemProgress           `json:"items"`
}

type PendingItem struct {
	WorkItemID string `json:"workItemId"`
	Title      string `json:"title"`
}

type DeliverySummary struct {
	DefaultBranch          string                 `json:"defaultBranch"`
	AheadOfDefaultCount    int                    `json:"aheadOfDefaultCount"`
	PendingItems           []PendingItem          `json:"pendingItems"`
	Branch                 string                 `json:"branch"`
	AheadCount             int                    `json:"aheadCount"`
	PendingWorkItemIDs     []string               `json:"pendingWorkItemIds"`
	PendingReleaseBranches []PendingReleaseBranch `json:"pendingReleaseBranches"`
}

type PendingReleaseBranch struct {
	WorkItemID string `json:"workItemId"`
	Title      string `json:"title"`
	Branch     string `json:"branch"`
	CommitHash string `json:"commitHash"`
}

// WorkspaceSummary identifies one observed repository and any read error encountered.
type WorkspaceSummary struct {
	DeliverySummary DeliverySummary          `json:"deliverySummary"`
	FinishActions   []scheduler.FinishAction `json:"finishActions,omitempty"`
	Path            string                   `json:"path"`
	Label           string                   `json:"label"`
	WorkItemCount   int                      `json:"workItemCount"`
	Error           string                   `json:"error,omitempty"`
}

// OverviewCounts aggregates unarchived WorkItems by derived ProgressState, plus Archived count.
type OverviewCounts struct {
	Total        int `json:"total"`
	Running      int `json:"running"`
	Waiting      int `json:"waiting"`
	Blocked      int `json:"blocked"`
	MergePending int `json:"mergePending"`
	Paused       int `json:"paused"`
	Idle         int `json:"idle"`
	Done         int `json:"done"`
	Cancelled    int `json:"cancelled"`
	Archived     int `json:"archived"`
}

// WorkItemCommit summarizes the Git commit produced by a WorkItem's isolated worktree integration.
type WorkItemCommit struct {
	Hash       string `json:"hash"`
	ShortHash  string `json:"shortHash"`
	Message    string `json:"message,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Integrated bool   `json:"integrated"`
	Pushed     bool   `json:"pushed"`
}

// WorkItemIntegration explains why a worktree integration could not finish.
type WorkItemIntegration struct {
	PrimaryHeadAtBlock string   `json:"primaryHeadAtBlock,omitempty"`
	Status             string   `json:"status"` // conflict | dirty-primary | blocked
	Summary            string   `json:"summary"`
	Detail             string   `json:"detail"`
	ConflictFiles      []string `json:"conflictFiles,omitempty"`
	DirtyFiles         []string `json:"dirtyFiles,omitempty"`
	TargetBranch       string   `json:"targetBranch,omitempty"`
	CommitHash         string   `json:"commitHash,omitempty"`
	WorktreePath       string   `json:"worktreePath,omitempty"`
}

// WorkItemEdge encodes a directed dependency edge between two nodes inside a WorkItem DAG.
type WorkItemEdge struct {
	FromNodeID string `json:"fromNodeId"`
	ToNodeID   string `json:"toNodeId"`
}

// WorkItemDepProgress reports the live status of one upstream WorkItem dependency.
type WorkItemDepProgress struct {
	WorkspacePath string `json:"workspacePath"`
	ProjectPath   string `json:"projectPath"`
	ProjectLabel  string `json:"projectLabel"`
	WorkItemID    string `json:"workItemId"`
	Title         string `json:"title,omitempty"`
	Require       string `json:"require"` // done | pushed
	Status        string `json:"status"`  // running | waiting | blocked | merge_pending | paused | idle | done | cancelled | missing
	Satisfied     bool   `json:"satisfied"`
	Failed        bool   `json:"failed"`
	Pushed        bool   `json:"pushed"`
	Reason        string `json:"reason,omitempty"`
}

// StandardsSummary counts review findings separately from the quantitative check.
type StandardsSummary struct {
	Hard        int                 `json:"hard"`
	Judgement   int                 `json:"judgement"`
	CheckStatus workflow.NodeStatus `json:"checkStatus,omitempty"`
}

func qualityBadges(nodes []workflow.TaskNode) (*StandardsSummary, string) {
	var summary StandardsSummary
	var verdict string
	for _, n := range nodes {
		if spec := n.VerifySpec; spec != nil && filepath.Base(spec.Command) == "jtao" && len(spec.Args) >= 2 && spec.Args[0] == "standards" && spec.Args[1] == "check" {
			summary.CheckStatus = n.Status
		}
		if n.NodeKind != workflow.NodeKindReview || n.Handoff == nil {
			continue
		}
		if n.Handoff.ReviewVerdict == nil {
			continue
		}
		review := *n.Handoff.ReviewVerdict
		if review.Validate() != nil {
			continue
		}
		if verdict != "changes-requested" {
			verdict = review.Verdict
		}
		for _, finding := range review.Standards {
			if finding.Severity == "hard" {
				summary.Hard++
			} else {
				summary.Judgement++
			}
		}
	}
	if verdict == "" && summary.CheckStatus == "" {
		return nil, ""
	}
	return &summary, verdict
}

// WorkItemProgress summarizes one WorkItem's progress and its DAG nodes.
type WorkItemProgress struct {
	OverlapPeers         []runner.OverlapPeer    `json:"overlapPeers,omitempty"`
	MergePreview         *runner.MergePreview    `json:"mergePreview,omitempty"`
	StandardsSummary     *StandardsSummary       `json:"standardsSummary,omitempty"`
	ReviewVerdict        string                  `json:"reviewVerdict,omitempty"`
	ID                   string                  `json:"id"`
	Title                string                  `json:"title"`
	Objective            string                  `json:"objective,omitempty"`
	WorkspacePath        string                  `json:"workspacePath"`
	ProjectPath          string                  `json:"projectPath"`
	ProjectLabel         string                  `json:"projectLabel"`
	OriginClient         string                  `json:"originClient,omitempty"`
	OriginTopicID        string                  `json:"originTopicId,omitempty"`
	OriginSessionID      string                  `json:"originSessionId,omitempty"`
	OriginTranscriptPath string                  `json:"originTranscriptPath,omitempty"`
	Archived             bool                    `json:"archived,omitempty"`
	ArchivedAt           string                  `json:"archivedAt,omitempty"`
	IsGitRepo            bool                    `json:"isGitRepo"`
	CanPush              bool                    `json:"canPush"`
	PrimaryBranch        string                  `json:"primaryBranch,omitempty"`
	PrimaryAhead         int                     `json:"primaryAhead,omitempty"`
	WorkItemStatus       workflow.WorkItemStatus `json:"workItemStatus"`
	IsolationMode        workflow.IsolationMode  `json:"isolationMode"`
	DeliveryMode         workflow.DeliveryMode   `json:"deliveryMode"`
	DeliveryState        workflow.DeliveryState  `json:"deliveryState,omitempty"`
	DeliveryRef          string                  `json:"deliveryRef,omitempty"`
	State                ProgressState           `json:"state"`
	RunID                string                  `json:"runId,omitempty"`
	Mode                 string                  `json:"mode,omitempty"`
	Provider             string                  `json:"provider,omitempty"`
	RunStatus            string                  `json:"runStatus,omitempty"`
	LiveProcess          bool                    `json:"liveProcess"`
	OwnerPID             int                     `json:"ownerPid,omitempty"`
	WorktreePath         string                  `json:"worktreePath,omitempty"`
	LogPath              string                  `json:"logPath,omitempty"`
	CurrentIteration     int                     `json:"currentIteration,omitempty"`
	MaxIterations        int                     `json:"maxIterations,omitempty"`
	DoneNodes            int                     `json:"doneNodes"`
	TotalNodes           int                     `json:"totalNodes"`
	ActiveNodeID         string                  `json:"activeNodeId,omitempty"`
	ActiveStartedAt      string                  `json:"activeStartedAt,omitempty"`
	TotalElapsedMs       int64                   `json:"totalElapsedMs"`
	StatusLine           string                  `json:"statusLine"`
	initialHead          string
	Commit               *WorkItemCommit       `json:"commit,omitempty"`
	Integration          *WorkItemIntegration  `json:"integration,omitempty"`
	IntegrationNodeID    string                `json:"integrationNodeId,omitempty"`
	DependsOn            []WorkItemDepProgress `json:"dependsOn,omitempty"`
	UpdatedAt            string                `json:"updatedAt"`
	Nodes                []NodeProgress        `json:"nodes"`
	Edges                []WorkItemEdge        `json:"edges,omitempty"`
}

// NodeAttempt summarizes one executed scheduler turn for a DAG node.
type NodeAttempt struct {
	Attempt      int    `json:"attempt"`
	Iteration    int    `json:"iteration"`
	PhaseState   string `json:"phaseState"`
	Outcome      string `json:"outcome,omitempty"`
	FailureClass string `json:"failureClass,omitempty"`
	FailureLabel string `json:"failureLabel,omitempty"`
	ElapsedMs    int64  `json:"elapsedMs"`
	StartedAt    string `json:"startedAt,omitempty"`
	FinishedAt   string `json:"finishedAt,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// NodeProgress captures concise per-node status for the inline node checklist.
type NodeProgress struct {
	ID               string              `json:"id"`
	Title            string              `json:"title"`
	Role             string              `json:"role"`
	NodeKind         workflow.NodeKind   `json:"nodeKind"`
	Status           workflow.NodeStatus `json:"status"`
	ElapsedMs        int64               `json:"elapsedMs"`
	StartedAt        string              `json:"startedAt,omitempty"`
	RetryCount       int                 `json:"retryCount"`
	MaxRetries       int                 `json:"maxRetries"`
	Summary          string              `json:"summary,omitempty"`
	Acceptance       string              `json:"acceptance,omitempty"`
	VerifyCommand    string              `json:"verifyCommand,omitempty"`
	LastFailureLabel string              `json:"lastFailureLabel,omitempty"`
	RetryReason      string              `json:"retryReason,omitempty"`
	Attempts         []NodeAttempt       `json:"attempts,omitempty"`
}

const (
	defaultOverviewRemoteWait = 1500 * time.Millisecond
	forcedOverviewRemoteWait  = 8 * time.Second
	overviewDeployWait        = 150 * time.Millisecond
	overviewDeployMaxAge      = time.Second
)

// OverviewOptions configures remote Git reconciliation and shared deploy probes.
type OverviewOptions struct {
	RemoteSync runner.RemoteSyncOptions
	Deploy     *deploy.Monitor
}

func defaultOverviewOptions() OverviewOptions {
	return OverviewOptions{RemoteSync: runner.RemoteSyncOptions{WaitBudget: defaultOverviewRemoteWait}}
}

// CollectOverview aggregates progress and records completed branch releases.
// Workspaces without an existing .jtao/workflow/workflow.db are skipped without creating files.
// Linked Git worktrees are attributed to their repository's primary (main) worktree project.
func CollectOverview(ctx context.Context, wf *workflow.SQLiteService, workspacePaths []string) OverviewSnapshot {
	return CollectOverviewWithOptions(ctx, wf, workspacePaths, defaultOverviewOptions())
}

type overviewBranchSyncKey struct {
	primaryDir string
	branch     string
}

type overviewRemoteTargetKey struct {
	primaryDir   string
	remote       string
	remoteBranch string
}

type pendingPushReconcileItem struct {
	itemIndex int
	isGit     bool
	commitKey overviewRemoteTargetKey
}

// CollectOverviewWithOptions aggregates WorkItem progress across all given workspaces
// with configurable remote push-status reconciliation.
func CollectOverviewWithOptions(ctx context.Context, wf *workflow.SQLiteService, workspacePaths []string, opts OverviewOptions) OverviewSnapshot {
	uniquePaths := normalizeUniquePaths(workspacePaths)

	type activeWorkspace struct {
		path        string
		projectPath string
		isGit       bool
		gitSync     runner.PrimaryGitSync
	}

	active := make([]activeWorkspace, 0, len(uniquePaths))
	projectPathSet := make(map[string]struct{}, len(uniquePaths))
	projectPaths := make([]string, 0, len(uniquePaths))

	for _, ws := range uniquePaths {
		if ctx.Err() != nil {
			return OverviewSnapshot{}
		}
		if !workflow.HasWorkflowDB(ws) {
			continue
		}
		var gitSync runner.PrimaryGitSync
		isGit := hasGitMarker(ws)
		projectPath := ws
		if isGit {
			gitSync = runner.ApplyCachedRemoteGitSync(runner.InspectPrimaryGitSync(ws))
			if primary := strings.TrimSpace(gitSync.PrimaryWorktree); primary != "" {
				if abs, err := filepath.Abs(primary); err == nil {
					projectPath = abs
				} else {
					projectPath = filepath.Clean(primary)
				}
			}
		}
		active = append(active, activeWorkspace{
			path:        ws,
			projectPath: projectPath,
			isGit:       isGit,
			gitSync:     gitSync,
		})
		if _, seen := projectPathSet[projectPath]; !seen {
			projectPathSet[projectPath] = struct{}{}
			projectPaths = append(projectPaths, projectPath)
		}
	}

	labels := buildProjectLabels(projectPaths)
	summaryByProject := make(map[string]*WorkspaceSummary, len(projectPaths))

	concStatus := scheduler.InspectConcurrencyStatus(ctx)
	snap := OverviewSnapshot{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Workspaces:  make([]WorkspaceSummary, 0, len(projectPaths)),
		Concurrency: &concStatus,
		Items:       make([]WorkItemProgress, 0),
	}

	targets := make(map[string]runner.DefaultTargetRefs)
	branchSyncCache := make(map[overviewBranchSyncKey]runner.PrimaryGitSync)
	reconcileIndex := make(map[overviewRemoteTargetKey]int)
	reconcileBatch := make([]runner.PrimaryGitSync, 0)
	reconcileItems := make([]pendingPushReconcileItem, 0)

	addReconcileCandidate := func(sync runner.PrimaryGitSync) (overviewRemoteTargetKey, bool) {
		if !sync.HasRemote || strings.TrimSpace(sync.PrimaryWorktree) == "" || strings.TrimSpace(sync.Remote) == "" || strings.TrimSpace(sync.RemoteBranch) == "" {
			return overviewRemoteTargetKey{}, false
		}
		key := overviewRemoteTargetKey{
			primaryDir:   filepath.Clean(sync.PrimaryWorktree),
			remote:       sync.Remote,
			remoteBranch: sync.RemoteBranch,
		}
		if _, exists := reconcileIndex[key]; !exists {
			reconcileIndex[key] = len(reconcileBatch)
			reconcileBatch = append(reconcileBatch, sync)
		}
		return key, true
	}

	for _, entry := range active {
		if ctx.Err() != nil {
			return OverviewSnapshot{}
		}
		summary := summaryByProject[entry.projectPath]
		if summary == nil {
			summary = &WorkspaceSummary{
				DeliverySummary: DeliverySummary{
					Branch:                 entry.gitSync.Branch,
					AheadCount:             entry.gitSync.AheadCount,
					PendingWorkItemIDs:     []string{},
					PendingReleaseBranches: []PendingReleaseBranch{},
					PendingItems:           []PendingItem{},
				},
				Path:  entry.projectPath,
				Label: labels[entry.projectPath],
			}
			actions, actionErr := scheduler.ReadFinishActions(entry.projectPath)
			summary.FinishActions = actions
			if entry.isGit {
				target := runner.ResolveDefaultTargetRefs(entry.projectPath)
				targets[entry.projectPath] = target
				summary.DeliverySummary.DefaultBranch = target.Branch
			}
			if actionErr != nil {
				summary.Error = actionErr.Error()
			}
			summaryByProject[entry.projectPath] = summary
		}

		if entry.gitSync.HasRemote && (entry.gitSync.AheadCount > 0 || opts.RemoteSync.Force) {
			addReconcileCandidate(entry.gitSync)
		}

		items, err := wf.ListWorkItems(ctx, entry.path, nil, 100)
		if err != nil {
			if summary.Error == "" {
				summary.Error = err.Error()
			} else {
				summary.Error = summary.Error + "; " + err.Error()
			}
			continue
		}

		target := targets[entry.projectPath]
		needsDefault := scheduler.IsPRMode(summary.FinishActions) && entry.gitSync.Branch != "" && entry.gitSync.Branch != target.Branch
		for _, wi := range items {
			if ctx.Err() != nil {
				return OverviewSnapshot{}
			}
			progress, commitSync, ok := buildWorkItemProgress(
				ctx,
				wf,
				entry.path,
				entry.projectPath,
				labels[entry.projectPath],
				entry.isGit,
				entry.gitSync,
				branchSyncCache,
				opts,
				wi,
			)
			if !ok {
				continue
			}
			needsDefault = needsDefault || progress.DeliveryState == workflow.DeliveryReadyForRelease
			itemIdx := len(snap.Items)
			snap.Items = append(snap.Items, progress)
			if progress.Archived {
				snap.Counts.Archived++
			} else {
				summary.WorkItemCount++
				incrementCounts(&snap.Counts, progress.State)
			}
			needsRemoteCheck := progress.State == StateDone &&
				progress.DeliveryMode == workflow.DeliveryMergeAndPush &&
				progress.Commit != nil &&
				progress.Commit.Integrated &&
				commitSync.HasRemote &&
				(!progress.Commit.Pushed || opts.RemoteSync.Force) &&
				(!progress.Archived || opts.RemoteSync.Force || commitSync.Branch == entry.gitSync.Branch)
			if needsRemoteCheck {
				if commitKey, ok := addReconcileCandidate(commitSync); ok {
					reconcileItems = append(reconcileItems, pendingPushReconcileItem{
						itemIndex: itemIdx,
						isGit:     entry.isGit,
						commitKey: commitKey,
					})
				}
			}
		}
		if needsDefault && target.Branch != "" {
			addReconcileCandidate(runner.PrimaryGitSync{PrimaryWorktree: entry.projectPath, Branch: target.Branch, Remote: "origin", RemoteBranch: target.Branch, HasRemote: true})
		}
	}

	if len(reconcileBatch) > 0 {
		reconciled := runner.ReconcilePrimaryGitSyncBatch(ctx, reconcileBatch, opts.RemoteSync)
		reconciledByKey := make(map[overviewRemoteTargetKey]runner.PrimaryGitSync, len(reconciled))
		for _, sync := range reconciled {
			key := overviewRemoteTargetKey{
				primaryDir:   filepath.Clean(sync.PrimaryWorktree),
				remote:       sync.Remote,
				remoteBranch: sync.RemoteBranch,
			}
			reconciledByKey[key] = sync
			if summary := summaryByProject[key.primaryDir]; summary != nil && sync.Branch == summary.DeliverySummary.Branch {
				summary.DeliverySummary.AheadCount = sync.AheadCount
			}
			target := targets[key.primaryDir]
			if sync.RemoteVerified && key.remote == "origin" && key.remoteBranch == target.Branch {
				target.SHA = sync.RemoteHead
				targets[key.primaryDir] = target
			}
		}
		for _, ref := range reconcileItems {
			item := &snap.Items[ref.itemIndex]
			commitSync, ok := reconciledByKey[ref.commitKey]
			if !ok || !commitSync.RemoteVerified || item.Commit == nil {
				continue
			}
			if commitSync.Branch == item.PrimaryBranch {
				item.PrimaryAhead = commitSync.AheadCount
			}
			item.Commit.Pushed = item.Commit.Integrated && runner.IsCommitPushed(commitSync.PrimaryWorktree, item.Commit.Hash, commitSync.RemoteRef)
			item.CanPush = deriveCanPush(item.DeliveryMode, ref.isGit, commitSync.PrimaryWorktree, item.PrimaryBranch, commitSync.HasRemote, item.Commit)
		}
	}

	for path, target := range targets {
		delivery := &summaryByProject[path].DeliverySummary
		delivery.AheadOfDefaultCount = runner.AheadOfDefaultCount(path, delivery.Branch, target)
	}
	// Aggregate only after remote reconciliation has settled the push status.
	for i := range snap.Items {
		item := &snap.Items[i]
		if item.State != StateDone {
			continue
		}
		target := targets[item.ProjectPath]
		ready := item.DeliveryMode == workflow.DeliveryBranchRelease && item.DeliveryState == workflow.DeliveryReadyForRelease
		branch, head := "", ""
		if item.Commit != nil {
			branch, head = item.Commit.Branch, item.Commit.Hash
		}
		if ready {
			branch = item.DeliveryRef
			if head == "" && item.IsGitRepo {
				head = runner.BranchCommit(item.ProjectPath, branch)
			}
		}
		landed := item.DeliveryState == workflow.DeliveryReleased
		if !landed && head != "" && (!item.Archived || ready) {
			landed = runner.IsReleaseBranchLanded(item.ProjectPath, branch, head, item.initialHead, item.ID, target)
			if ready && landed {
				if err := wf.MarkWorkItemReleased(ctx, item.WorkspacePath, item.ID, ""); err == nil {
					item.DeliveryState = workflow.DeliveryReleased
				} else {
					summaryByProject[item.ProjectPath].Error = err.Error()
					landed = false
				}
			}
		}
		if item.Archived {
			continue
		}
		delivery := &summaryByProject[item.ProjectPath].DeliverySummary
		if item.CanPush {
			delivery.PendingWorkItemIDs = append(delivery.PendingWorkItemIDs, item.ID)
		}
		if !landed && (ready || item.Commit != nil && item.Commit.Integrated) {
			delivery.PendingItems = append(delivery.PendingItems, PendingItem{WorkItemID: item.ID, Title: item.Title})
		}
		if ready && !landed {
			delivery.PendingReleaseBranches = append(delivery.PendingReleaseBranches, PendingReleaseBranch{WorkItemID: item.ID, Title: item.Title, Branch: branch, CommitHash: head})
		}
	}

	for _, projectPath := range projectPaths {
		if summary := summaryByProject[projectPath]; summary != nil {
			snap.Workspaces = append(snap.Workspaces, *summary)
		}
	}
	sort.SliceStable(snap.Workspaces, func(i, j int) bool {
		if snap.Workspaces[i].Label != snap.Workspaces[j].Label {
			return snap.Workspaces[i].Label < snap.Workspaces[j].Label
		}
		return snap.Workspaces[i].Path < snap.Workspaces[j].Path
	})

	sort.SliceStable(snap.Items, func(i, j int) bool {
		ri, rj := stateSortRank(snap.Items[i].State), stateSortRank(snap.Items[j].State)
		if ri != rj {
			return ri < rj
		}
		if snap.Items[i].UpdatedAt != snap.Items[j].UpdatedAt {
			return snap.Items[i].UpdatedAt > snap.Items[j].UpdatedAt
		}
		return snap.Items[i].ID < snap.Items[j].ID
	})

	attachWorktreePreviews(snap.Items)
	// Slow or misconfigured deployments must not hide WorkItem progress. Cold
	// targets can be unknown on the first frame and update on the next SSE poll.
	monitor := opts.Deploy
	if monitor == nil {
		monitor = new(deploy.Monitor)
	}
	deployCtx, cancel := context.WithTimeout(ctx, overviewDeployWait)
	defer cancel()
	snap.DeployTargets, _ = monitor.Snapshot(deployCtx, overviewDeployMaxAge)
	return snap
}

func resolveCommitBranchSync(
	primarySync runner.PrimaryGitSync,
	integratedBranch string,
	cache map[overviewBranchSyncKey]runner.PrimaryGitSync,
) runner.PrimaryGitSync {
	branch := strings.TrimSpace(integratedBranch)
	if branch == "" || branch == primarySync.Branch || strings.TrimSpace(primarySync.PrimaryWorktree) == "" {
		return primarySync
	}
	key := overviewBranchSyncKey{
		primaryDir: filepath.Clean(primarySync.PrimaryWorktree),
		branch:     branch,
	}
	if cached, ok := cache[key]; ok {
		return cached
	}
	resolved := runner.ApplyCachedRemoteGitSync(runner.InspectBranchGitSync(primarySync.PrimaryWorktree, branch))
	cache[key] = resolved
	return resolved
}

func deriveCanPush(
	deliveryMode workflow.DeliveryMode,
	isGit bool,
	primaryWorktree string,
	primaryBranch string,
	hasRemote bool,
	commit *WorkItemCommit,
) bool {
	if deliveryMode != workflow.DeliveryMergeAndPush || !isGit || !hasRemote || primaryBranch == "" ||
		commit == nil || !commit.Integrated || commit.Pushed {
		return false
	}
	branchMatches := commit.Branch == "" || commit.Branch == primaryBranch
	return branchMatches && runner.IsCommitOnHead(primaryWorktree, commit.Hash)
}

func buildWorkItemProgress(
	ctx context.Context,
	wf *workflow.SQLiteService,
	ws string,
	projectPath string,
	projectLabel string,
	isGit bool,
	gitSync runner.PrimaryGitSync,
	branchSyncCache map[overviewBranchSyncKey]runner.PrimaryGitSync,
	opts OverviewOptions,
	wi workflow.WorkItem,
) (WorkItemProgress, runner.PrimaryGitSync, bool) {
	runSnap, _ := scheduler.InspectRun(ctx, wf, ws, "", wi.ID)

	var detail *workflow.WorkItemDetail
	if runSnap != nil && runSnap.WorkItem != nil {
		detail = runSnap.WorkItem
	} else {
		detail, _ = wf.GetWorkItem(ctx, ws, wi.ID)
	}
	if detail == nil {
		return WorkItemProgress{}, runner.PrimaryGitSync{}, false
	}

	turnTiming := collectTurnTimings(runSnap)
	nodes := make([]NodeProgress, 0, len(detail.Nodes))
	doneCount := 0
	var activeNodes []workflow.TaskNode
	var blockedNodes []workflow.TaskNode

	for _, n := range detail.Nodes {
		if n.Status == workflow.NodeDone {
			doneCount++
		}
		if n.Status == workflow.NodeActive {
			activeNodes = append(activeNodes, n)
		}
		if n.Status == workflow.NodeBlocked || n.Status == workflow.NodeFailed {
			blockedNodes = append(blockedNodes, n)
		}

		timing := turnTiming.byNode[n.ID]
		summary := ""
		if n.Handoff != nil && strings.TrimSpace(n.Handoff.Summary) != "" {
			summary = strings.TrimSpace(n.Handoff.Summary)
		} else if timing.summary != "" {
			summary = timing.summary
		} else if detail.OriginClient == workflow.CommandGovernanceOrigin && n.Status == workflow.NodePending {
			// The inspector normally shows a handoff. A new governance item
			// must be reviewable before it has ever had a run.
			summary = n.Objective
		}

		verifyCmd := ""
		if n.VerifySpec != nil && strings.TrimSpace(n.VerifySpec.Command) != "" {
			if len(n.VerifySpec.Args) > 0 {
				verifyCmd = strings.TrimSpace(n.VerifySpec.Command + " " + strings.Join(n.VerifySpec.Args, " "))
			} else {
				verifyCmd = strings.TrimSpace(n.VerifySpec.Command)
			}
		}
		nodeProg := NodeProgress{
			ID:            n.ID,
			Title:         n.Title,
			Role:          n.Role,
			NodeKind:      n.NodeKind,
			Status:        n.Status,
			ElapsedMs:     timing.elapsedMs,
			StartedAt:     timing.activeStartedAt,
			RetryCount:    n.RetryCount,
			MaxRetries:    n.MaxRetries,
			Summary:       summary,
			Acceptance:    strings.TrimSpace(n.Acceptance),
			VerifyCommand: verifyCmd,
		}
		if n.RetryCount > 0 || n.Status == workflow.NodeBlocked || n.Status == workflow.NodeFailed {
			nodeProg.LastFailureLabel = timing.lastFailureLabel
			nodeProg.RetryReason = timing.retryReason
		}
		if n.RetryCount > 0 || len(timing.attempts) > 1 {
			nodeProg.Attempts = timing.attempts
		}

		nodes = append(nodes, nodeProg)
	}

	edges := make([]WorkItemEdge, 0, len(detail.Edges))
	for _, e := range detail.Edges {
		edges = append(edges, WorkItemEdge{
			FromNodeID: e.FromNodeID,
			ToNodeID:   e.ToNodeID,
		})
	}

	state := deriveProgressState(*detail, runSnap, len(blockedNodes) > 0)
	updatedAt := detail.UpdatedAt
	if runSnap != nil && runSnap.Run.UpdatedAt > updatedAt {
		updatedAt = runSnap.Run.UpdatedAt
	}

	var depProgress []WorkItemDepProgress
	if len(detail.DependsOn) > 0 {
		eval := scheduler.EvaluateWorkItemDependenciesWithOptions(ctx, wf, ws, detail.DependsOn, scheduler.DependencyEvalOptions{
			RemoteSync: opts.RemoteSync,
		})
		depProgress = make([]WorkItemDepProgress, 0, len(eval.Items))
		for _, depItem := range eval.Items {
			depProjPath := depItem.WorkspaceRoot
			if hasGitMarker(depItem.WorkspaceRoot) {
				if primary, err := runner.ResolvePrimaryWorktree(depItem.WorkspaceRoot); err == nil && strings.TrimSpace(primary) != "" {
					depProjPath = primary
				}
			}
			depProgress = append(depProgress, WorkItemDepProgress{
				WorkspacePath: depItem.WorkspaceRoot,
				ProjectPath:   depProjPath,
				ProjectLabel:  filepath.Base(depProjPath),
				WorkItemID:    depItem.WorkItemID,
				Title:         depItem.Title,
				Require:       depItem.Require,
				Status:        depItem.Status,
				Satisfied:     depItem.Satisfied,
				Failed:        depItem.Failed,
				Pushed:        depItem.Pushed,
				Reason:        depItem.Reason,
			})
		}
	}

	originClient := strings.TrimSpace(detail.OriginClient)
	var transcriptPath string
	if originClient != "t3code" {
		transcriptPath = resolveAntigravityTranscript(detail.OriginSessionID)
	}
	standards, verdict := qualityBadges(detail.Nodes)
	out := WorkItemProgress{
		StandardsSummary: standards, ReviewVerdict: verdict,
		ID:                   detail.ID,
		Title:                detail.Title,
		Objective:            strings.TrimSpace(detail.Objective),
		WorkspacePath:        ws,
		ProjectPath:          projectPath,
		ProjectLabel:         projectLabel,
		OriginClient:         originClient,
		OriginTopicID:        detail.OriginTopicID,
		OriginSessionID:      strings.TrimSpace(detail.OriginSessionID),
		OriginTranscriptPath: transcriptPath,
		Archived:             strings.TrimSpace(detail.ArchivedAt) != "",
		ArchivedAt:           strings.TrimSpace(detail.ArchivedAt),
		IsGitRepo:            isGit,
		PrimaryBranch:        gitSync.Branch,
		PrimaryAhead:         gitSync.AheadCount,
		WorkItemStatus:       detail.Status,
		IsolationMode:        detail.IsolationMode,
		DeliveryMode:         detail.DeliveryMode,
		DeliveryState:        detail.DeliveryState,
		DeliveryRef:          detail.DeliveryRef,
		State:                state,
		DoneNodes:            doneCount,
		TotalNodes:           len(detail.Nodes),
		TotalElapsedMs:       turnTiming.totalElapsedMs,
		DependsOn:            depProgress,
		UpdatedAt:            updatedAt,
		Nodes:                nodes,
		Edges:                edges,
	}

	commitSync := gitSync
	if runSnap != nil {
		out.RunID = runSnap.Run.ID
		out.Mode = runSnap.Run.Mode
		out.Provider = runSnap.Run.Provider
		out.RunStatus = runSnap.Run.Status
		out.LiveProcess = runSnap.LiveProcess
		out.CurrentIteration = runSnap.Run.CurrentIteration
		out.MaxIterations = runSnap.Run.MaxIterations
		if runSnap.Lease != nil && runSnap.LiveProcess {
			out.OwnerPID = runSnap.Lease.OwnerPID
		}
		if strings.TrimSpace(runSnap.LogPath) != "" {
			out.LogPath = strings.TrimSpace(runSnap.LogPath)
		}
		if wt := runSnap.Run.Worktree; wt != nil {
			out.initialHead = wt.InitialHead
			out.IntegrationNodeID = wt.IntegrationNodeID
			if strings.TrimSpace(wt.Path) != "" {
				out.WorktreePath = strings.TrimSpace(wt.Path)
			}
			if strings.TrimSpace(wt.IntegratedCommit) != "" {
				hash := strings.TrimSpace(wt.IntegratedCommit)
				short := hash
				if len(short) > 8 {
					short = short[:8]
				}
				commitSync = resolveCommitBranchSync(gitSync, wt.IntegratedBranch, branchSyncCache)
				pushed := wt.Integrated && runner.IsCommitPushed(commitSync.PrimaryWorktree, hash, commitSync.RemoteRef)
				out.Commit = &WorkItemCommit{
					Hash:       hash,
					ShortHash:  short,
					Message:    strings.TrimSpace(wt.IntegratedMessage),
					Branch:     strings.TrimSpace(wt.IntegratedBranch),
					Integrated: wt.Integrated,
					Pushed:     pushed,
				}
			}
			out.Integration = buildWorkItemIntegration(wt, runSnap.Run.SummaryText, gitSync.Branch, state == StateBlocked && len(blockedNodes) == 0)
		}
	}

	out.CanPush = deriveCanPush(out.DeliveryMode, isGit, gitSync.PrimaryWorktree, gitSync.Branch, gitSync.HasRemote, out.Commit)

	if len(activeNodes) > 0 {
		out.ActiveNodeID = activeNodes[0].ID
		if timing, ok := turnTiming.byNode[activeNodes[0].ID]; ok && timing.activeStartedAt != "" {
			out.ActiveStartedAt = timing.activeStartedAt
		} else if state == StateRunning {
			out.ActiveStartedAt = activeNodes[0].UpdatedAt
		}
	}

	out.StatusLine = deriveStatusLine(state, *detail, runSnap, activeNodes, blockedNodes, out.Integration)
	return out, commitSync, true
}

type nodeTurnTiming struct {
	elapsedMs        int64
	activeStartedAt  string
	summary          string
	lastFailureLabel string
	retryReason      string
	attempts         []NodeAttempt
}

type runTurnTimings struct {
	byNode         map[string]nodeTurnTiming
	totalElapsedMs int64
}

func collectTurnTimings(runSnap *scheduler.RunSnapshot) runTurnTimings {
	res := runTurnTimings{byNode: make(map[string]nodeTurnTiming)}
	if runSnap == nil {
		return res
	}
	turns := make([]scheduler.TurnRecord, len(runSnap.Turns))
	copy(turns, runSnap.Turns)
	sort.SliceStable(turns, func(i, j int) bool {
		if turns[i].Iteration != turns[j].Iteration {
			return turns[i].Iteration < turns[j].Iteration
		}
		return turns[i].StartedAt < turns[j].StartedAt
	})

	for _, turn := range turns {
		entry := res.byNode[turn.NodeID]
		if turn.ElapsedMs > 0 {
			entry.elapsedMs += turn.ElapsedMs
			res.totalElapsedMs += turn.ElapsedMs
		}
		if turn.PhaseState == "started" && turn.StartedAt != "" {
			entry.activeStartedAt = turn.StartedAt
		}
		reason := extractTurnReason(turn.Handoff)
		if turn.Handoff != nil && strings.TrimSpace(turn.Handoff.Summary) != "" {
			entry.summary = strings.TrimSpace(turn.Handoff.Summary)
		}

		failureLabel := formatTurnFailureLabel(turn.PhaseState, turn.Outcome, turn.FailureClass)
		attempt := NodeAttempt{
			Attempt:      len(entry.attempts) + 1,
			Iteration:    turn.Iteration,
			PhaseState:   turn.PhaseState,
			Outcome:      string(turn.Outcome),
			FailureClass: turn.FailureClass,
			FailureLabel: failureLabel,
			ElapsedMs:    turn.ElapsedMs,
			StartedAt:    turn.StartedAt,
			FinishedAt:   turn.FinishedAt,
			Reason:       reason,
		}
		entry.attempts = append(entry.attempts, attempt)

		if isRetryableOrFailedTurn(turn) {
			if failureLabel != "" {
				entry.lastFailureLabel = failureLabel
			}
			if reason != "" {
				entry.retryReason = reason
			} else if failureLabel != "" {
				entry.retryReason = failureLabel
			}
		}

		res.byNode[turn.NodeID] = entry
	}
	return res
}

func isRetryableOrFailedTurn(turn scheduler.TurnRecord) bool {
	if turn.PhaseState == "crashed" {
		return true
	}
	switch turn.Outcome {
	case scheduler.OutcomeBlocked, scheduler.OutcomeInfraRetry, scheduler.OutcomeFailed, scheduler.OutcomeHumanGate:
		return true
	default:
		return false
	}
}

func extractTurnReason(handoff *workflow.NodeHandoff) string {
	if handoff == nil {
		return ""
	}
	for _, b := range handoff.Blockers {
		if trimmed := strings.TrimSpace(b); trimmed != "" {
			return trimmed
		}
	}
	return strings.TrimSpace(handoff.Summary)
}

func formatTurnFailureLabel(phaseState string, outcome scheduler.Outcome, failureClass string) string {
	if phaseState == "crashed" {
		return "进程异常退出"
	}
	switch strings.ToLower(strings.TrimSpace(failureClass)) {
	case scheduler.FailureReviewChanges:
		return "评审要求修改"
	case scheduler.FailureVerify, "verification-failed":
		return "校验未通过"
	case "no-progress":
		if outcome == scheduler.OutcomeBlocked {
			return "未通过/上报阻塞"
		}
		return "未产生进展"
	case "runtime-error":
		return "运行异常"
	case "tool-error":
		return "工具调用异常"
	case "rate-limited":
		return "触发限流退避"
	case "provider-overloaded":
		return "模型过载退避"
	case "ownership-gate":
		return "文件归属拦截"
	case "safety-gate":
		return "安全门禁拦截"
	case "budget-exhausted":
		return "预算耗尽"
	case "stop-requested":
		return "已暂停"
	}
	switch outcome {
	case scheduler.OutcomeBlocked:
		return "上报阻塞"
	case scheduler.OutcomeInfraRetry:
		return "自动退避重试"
	case scheduler.OutcomeFailed:
		return "执行失败"
	case scheduler.OutcomeHumanGate:
		return "需人工介入"
	default:
		return ""
	}
}

func deriveProgressState(detail workflow.WorkItemDetail, runSnap *scheduler.RunSnapshot, hasBlockedNode bool) ProgressState {
	if detail.Status == workflow.WorkDone {
		return StateDone
	}
	if detail.Status == workflow.WorkCancelled {
		return StateCancelled
	}
	if runSnap != nil && runSnap.Run.Status == string(workflow.WorkMergePending) {
		return StateMergePending
	}
	if runSnap != nil && runSnap.LiveProcess {
		if runSnap.Run.Status == "waiting" {
			return StateWaiting
		}
		return StateRunning
	}
	if detail.Status == workflow.WorkBlocked || hasBlockedNode {
		return StateBlocked
	}
	if runSnap != nil {
		switch runSnap.Run.Status {
		case "blocked", "failed", "human-gate":
			return StateBlocked
		case "stopped", "crashed", "running", "waiting", "backoff":
			return StatePaused
		}
	}
	if detail.Status == workflow.WorkExecuting {
		return StatePaused
	}
	return StateIdle
}

func deriveStatusLine(
	state ProgressState,
	detail workflow.WorkItemDetail,
	runSnap *scheduler.RunSnapshot,
	activeNodes []workflow.TaskNode,
	blockedNodes []workflow.TaskNode,
	integration *WorkItemIntegration,
) string {
	switch state {
	case StateWaiting:
		if runSnap != nil && strings.TrimSpace(runSnap.Run.SummaryText) != "" {
			return strings.TrimSpace(runSnap.Run.SummaryText)
		}
		return "等待调度或前置依赖就绪"

	case StateMergePending:
		if integration != nil {
			return integration.Summary
		}
		if runSnap != nil && strings.TrimSpace(runSnap.Run.SummaryText) != "" {
			return strings.TrimSpace(runSnap.Run.SummaryText)
		}
		return "隔离工作区已提交，待合入主工作区"

	case StateRunning:
		if runSnap != nil && runSnap.Run.Status == "backoff" && strings.TrimSpace(runSnap.Run.SummaryText) != "" {
			return strings.TrimSpace(runSnap.Run.SummaryText)
		}
		if len(activeNodes) == 1 {
			return fmt.Sprintf("正在执行 %s · %s", activeNodes[0].ID, activeNodes[0].Title)
		}
		if len(activeNodes) > 1 {
			ids := make([]string, 0, len(activeNodes))
			for _, n := range activeNodes {
				ids = append(ids, n.ID)
			}
			return fmt.Sprintf("并行执行 %d 个节点：%s", len(activeNodes), strings.Join(ids, ", "))
		}
		return "后台调度中"

	case StateBlocked:
		if len(blockedNodes) > 0 {
			n := blockedNodes[0]
			if n.Handoff != nil {
				if len(n.Handoff.Blockers) > 0 && strings.TrimSpace(n.Handoff.Blockers[0]) != "" {
					return fmt.Sprintf("阻塞于 %s：%s", n.ID, strings.TrimSpace(n.Handoff.Blockers[0]))
				}
				if strings.TrimSpace(n.Handoff.Summary) != "" {
					return fmt.Sprintf("阻塞于 %s：%s", n.ID, strings.TrimSpace(n.Handoff.Summary))
				}
			}
			return fmt.Sprintf("阻塞于 %s · %s", n.ID, n.Title)
		}
		if integration != nil && strings.TrimSpace(integration.Summary) != "" {
			return integration.Summary
		}
		if runSnap != nil && strings.TrimSpace(runSnap.Run.SummaryText) != "" {
			return strings.TrimSpace(runSnap.Run.SummaryText)
		}
		return "工单已阻塞，等待介入"

	case StatePaused:
		if runSnap != nil {
			if strings.TrimSpace(runSnap.Run.StopReason) != "" {
				return fmt.Sprintf("已暂停：%s", strings.TrimSpace(runSnap.Run.StopReason))
			}
			if runSnap.Run.Status == "running" && !runSnap.LiveProcess {
				return "后台进程已退出（未正常结束）"
			}
		}
		return "执行已暂停，可随时恢复"

	case StateDone:
		if runSnap != nil && strings.TrimSpace(runSnap.Run.SummaryText) != "" {
			return strings.TrimSpace(runSnap.Run.SummaryText)
		}
		return fmt.Sprintf("全部 %d 个节点已完成", len(detail.Nodes))

	case StateCancelled:
		return "已手动终止，不再继续执行"

	default:
		if detail.OriginClient == workflow.CommandGovernanceOrigin {
			return "待审阅 · 在节点详情查看自愈记录，按需手动启动"
		}
		return fmt.Sprintf("已建单待执行 · 共 %d 个节点", len(detail.Nodes))
	}
}

func incrementCounts(c *OverviewCounts, state ProgressState) {
	c.Total++
	switch state {
	case StateRunning:
		c.Running++
	case StateWaiting:
		c.Waiting++
	case StateBlocked:
		c.Blocked++
	case StateMergePending:
		c.MergePending++
	case StatePaused:
		c.Paused++
	case StateIdle:
		c.Idle++
	case StateDone:
		c.Done++
	case StateCancelled:
		c.Cancelled++
	}
}

func stateSortRank(state ProgressState) int {
	switch state {
	case StateRunning:
		return 0
	case StateWaiting:
		return 1
	case StateBlocked:
		return 2
	case StateMergePending:
		return 3
	case StatePaused:
		return 4
	case StateIdle:
		return 5
	case StateDone:
		return 6
	case StateCancelled:
		return 7
	default:
		return 8
	}
}

func resolveAntigravityTranscript(sessionID string) string {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" || strings.Contains(trimmed, "/") || strings.Contains(trimmed, "\\") || strings.Contains(trimmed, "..") {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	candidate := filepath.Join(home, ".gemini", "antigravity", "brain", trimmed, ".system_generated", "logs", "transcript.jsonl")
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate
	}
	return ""
}

func normalizeUniquePaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			continue
		}
		if _, dup := seen[abs]; dup {
			continue
		}
		seen[abs] = struct{}{}
		out = append(out, abs)
	}
	sort.Strings(out)
	return out
}

func buildProjectLabels(paths []string) map[string]string {
	baseCounts := make(map[string]int, len(paths))
	for _, p := range paths {
		baseCounts[filepath.Base(p)]++
	}
	labels := make(map[string]string, len(paths))
	for _, p := range paths {
		base := filepath.Base(p)
		if baseCounts[base] > 1 {
			parent := filepath.Base(filepath.Dir(p))
			labels[p] = parent + "/" + base
		} else {
			labels[p] = base
		}
	}
	return labels
}

func hasGitMarker(ws string) bool {
	_, err := os.Stat(filepath.Join(ws, ".git"))
	return err == nil
}

func buildWorkItemIntegration(
	wt *runner.WorktreeHandle,
	fallbackSummary string,
	primaryBranch string,
	blockedWithoutNodeFailure bool,
) *WorkItemIntegration {
	if wt == nil || wt.Integrated {
		return nil
	}
	raw := strings.TrimSpace(wt.IntegrationError)
	if raw == "" && blockedWithoutNodeFailure {
		candidate := strings.TrimSpace(fallbackSummary)
		lower := strings.ToLower(candidate)
		if strings.Contains(lower, "worktree") || strings.Contains(lower, "rebase") || strings.Contains(lower, "primary worktree") || strings.Contains(lower, "integration") {
			raw = candidate
		}
	}
	if raw == "" && wt.IntegrationStatus == "" && len(wt.ConflictFiles)+len(wt.DirtyFiles) == 0 {
		return nil
	}

	targetBranch := strings.TrimSpace(wt.IntegratedBranch)
	if targetBranch == "" {
		targetBranch = strings.TrimSpace(primaryBranch)
	}

	info := &WorkItemIntegration{
		Status:             "blocked",
		PrimaryHeadAtBlock: wt.PrimaryHeadAtBlock,
		Detail:             raw,
		TargetBranch:       targetBranch,
		CommitHash:         strings.TrimSpace(wt.IntegratedCommit),
		WorktreePath:       strings.TrimSpace(wt.Path),
	}

	status := wt.IntegrationStatus
	if status == "" {
		lower := strings.ToLower(raw)
		switch {
		case len(wt.ConflictFiles) > 0:
			status = "conflict"
		case len(wt.DirtyFiles) > 0 || strings.Contains(lower, "primary worktree has uncommitted changes") ||
			strings.Contains(lower, "primary worktree became dirty") ||
			strings.HasPrefix(lower, "fast-forward refused with uncommitted primary changes:"):
			status = "dirty-primary"
		case strings.Contains(lower, "conflict") || strings.Contains(lower, "could not apply"):
			status = "conflict"
		}
	}
	switch status {
	case "dirty-primary":
		info.Status = "dirty-primary"
		info.DirtyFiles = wt.DirtyFiles
		if len(info.DirtyFiles) == 0 {
			info.DirtyFiles = extractDirtyFiles(raw)
		}
		if targetBranch != "" {
			info.Summary = fmt.Sprintf("主工作区（%s）存在未提交改动，已暂停合入", targetBranch)
		} else {
			info.Summary = "主工作区存在未提交改动，已暂停合入"
		}
	case "conflict", "rebase-conflict":
		info.Status = "conflict"
		info.ConflictFiles = wt.ConflictFiles
		if len(info.ConflictFiles) == 0 {
			info.ConflictFiles = extractConflictFiles(raw)
		}
		if targetBranch != "" && len(info.ConflictFiles) > 0 {
			info.Summary = fmt.Sprintf("合入分支 %s 发生 Rebase 冲突（%d 个文件）", targetBranch, len(info.ConflictFiles))
		} else if len(info.ConflictFiles) > 0 {
			info.Summary = fmt.Sprintf("Rebase 合入冲突（%d 个文件）", len(info.ConflictFiles))
		} else if targetBranch != "" {
			info.Summary = fmt.Sprintf("合入分支 %s 发生 Rebase 冲突，需处理冲突后重试合入", targetBranch)
		} else {
			info.Summary = "Rebase 合入冲突，需处理冲突后重试合入"
		}
	default:
		info.Summary = summarizeGenericIntegrationError(raw)
	}

	return info
}

func extractConflictFiles(raw string) []string {
	seen := make(map[string]struct{})
	var files []string
	normalized := strings.ReplaceAll(raw, "\r", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		trimmed := strings.TrimSpace(line)
		const marker = "Merge conflict in "
		idx := strings.Index(trimmed, marker)
		if idx < 0 {
			continue
		}
		file := strings.TrimSpace(trimmed[idx+len(marker):])
		file = strings.TrimRight(file, ").;")
		if file == "" {
			continue
		}
		if _, dup := seen[file]; dup {
			continue
		}
		seen[file] = struct{}{}
		files = append(files, file)
	}
	return files
}

func extractDirtyFiles(raw string) []string {
	markers := []string{
		"uncommitted changes (",
		"uncommitted changes that overlap incoming commits (",
		"became dirty before integration (",
	}
	for _, marker := range markers {
		idx := strings.Index(raw, marker)
		if idx < 0 {
			continue
		}
		rest := raw[idx+len(marker):]
		end := strings.IndexByte(rest, ')')
		if end < 0 {
			continue
		}
		chunk := strings.TrimSpace(rest[:end])
		if chunk == "" {
			continue
		}
		parts := strings.Split(chunk, ",")
		var files []string
		for _, part := range parts {
			item := strings.TrimSpace(part)
			if item != "" {
				files = append(files, item)
			}
		}
		return files
	}
	return nil
}

func summarizeGenericIntegrationError(raw string) string {
	firstLine := strings.TrimSpace(strings.Split(strings.ReplaceAll(raw, "\r", "\n"), "\n")[0])
	if semi := strings.Index(firstLine, "; worktree preserved at "); semi > 0 {
		firstLine = strings.TrimSpace(firstLine[:semi])
	}
	if firstLine == "" {
		return "合入主工作区阻塞，请查看详情"
	}
	return "合入阻塞：" + firstLine
}

func attachWorktreePreviews(items []WorkItemProgress) {
	type key struct{ project, file string }
	owners := map[key][]int{}
	peers := make([]map[int][]string, len(items))
	for i, item := range items {
		if item.Archived || item.State == StateDone || item.State == StateCancelled || item.WorktreePath == "" || item.ProjectPath == "" || item.WorktreePath == item.ProjectPath || item.Commit != nil && item.Commit.Integrated {
			continue
		}
		preview := runner.CachedWorktreePreview(item.ProjectPath, item.WorktreePath)
		items[i].MergePreview = preview.Merge
		peers[i] = map[int][]string{}
		for _, file := range preview.Files {
			k := key{item.ProjectPath, file}
			for _, j := range owners[k] {
				if items[j].WorktreePath == item.WorktreePath {
					continue
				}
				peers[i][j] = append(peers[i][j], file)
				peers[j][i] = append(peers[j][i], file)
			}
			owners[k] = append(owners[k], i)
		}
	}
	for i, byPeer := range peers {
		for j, files := range byPeer {
			items[i].OverlapPeers = append(items[i].OverlapPeers, runner.OverlapPeer{WorkItemID: items[j].ID, Files: files})
		}
		list := items[i].OverlapPeers
		sort.Slice(list, func(a, b int) bool { return list[a].WorkItemID < list[b].WorkItemID })
	}
}
