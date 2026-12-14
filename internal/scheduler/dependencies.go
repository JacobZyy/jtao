package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

// WorkItemDependencyStatus captures the live evaluation of one upstream WorkItem dependency.
type WorkItemDependencyStatus struct {
	WorkspaceRoot string `json:"workspaceRoot"`
	WorkItemID    string `json:"workItemId"`
	Title         string `json:"title,omitempty"`
	Require       string `json:"require"` // done | pushed
	Status        string `json:"status"`  // running | waiting | blocked | paused | idle | done | cancelled | missing
	Satisfied     bool   `json:"satisfied"`
	Failed        bool   `json:"failed"`
	Pushed        bool   `json:"pushed"`
	Reason        string `json:"reason,omitempty"`
}

// DependencyEvalResult summarizes whether all upstream WorkItem dependencies are satisfied.
type DependencyEvalResult struct {
	AllSatisfied bool                       `json:"allSatisfied"`
	Failed       bool                       `json:"failed"`
	FailureNote  string                     `json:"failureNote,omitempty"`
	WaitNote     string                     `json:"waitNote,omitempty"`
	Items        []WorkItemDependencyStatus `json:"items,omitempty"`
}

const defaultDependencyRemoteSyncWait = 2 * time.Second

// DependencyEvalOptions configures optional remote git reconciliation when evaluating dependencies.
type DependencyEvalOptions struct {
	RemoteSync runner.RemoteSyncOptions
}

// EvaluateWorkItemDependencies inspects all upstream WorkItem dependencies read-only
// without modifying or creating files in upstream workspaces.
func EvaluateWorkItemDependencies(
	ctx context.Context,
	wf *workflow.SQLiteService,
	workspaceRoot string,
	deps []workflow.WorkItemDependency,
) DependencyEvalResult {
	return EvaluateWorkItemDependenciesWithOptions(ctx, wf, workspaceRoot, deps, DependencyEvalOptions{
		RemoteSync: runner.RemoteSyncOptions{WaitBudget: defaultDependencyRemoteSyncWait},
	})
}

// EvaluateWorkItemDependenciesWithOptions inspects all upstream WorkItem dependencies using
// the provided remote push-status reconciliation options.
func EvaluateWorkItemDependenciesWithOptions(
	ctx context.Context,
	wf *workflow.SQLiteService,
	workspaceRoot string,
	deps []workflow.WorkItemDependency,
	opts DependencyEvalOptions,
) DependencyEvalResult {
	if len(deps) == 0 {
		return DependencyEvalResult{AllSatisfied: true}
	}

	res := DependencyEvalResult{
		AllSatisfied: true,
		Items:        make([]WorkItemDependencyStatus, 0, len(deps)),
	}
	var waitingParts []string
	var failureParts []string

	for _, dep := range deps {
		depWS := strings.TrimSpace(dep.WorkspaceRoot)
		if depWS == "" {
			depWS = workspaceRoot
		} else if abs, err := filepath.Abs(depWS); err == nil {
			depWS = abs
		}
		req := strings.ToLower(strings.TrimSpace(dep.Require))
		if req == "" {
			req = "done"
		}

		itemStatus := WorkItemDependencyStatus{
			WorkspaceRoot: depWS,
			WorkItemID:    dep.WorkItemID,
			Require:       req,
		}

		if !workflow.HasWorkflowDB(depWS) {
			itemStatus.Status = "missing"
			itemStatus.Failed = true
			itemStatus.Reason = fmt.Sprintf("上游仓库 %s 未初始化 workflow.db", filepath.Base(depWS))
			res.AllSatisfied = false
			res.Failed = true
			failureParts = append(failureParts, fmt.Sprintf("%s/%s 缺失", filepath.Base(depWS), dep.WorkItemID))
			res.Items = append(res.Items, itemStatus)
			continue
		}

		upDetail, err := wf.GetWorkItem(ctx, depWS, dep.WorkItemID)
		if err != nil || upDetail == nil {
			itemStatus.Status = "missing"
			itemStatus.Failed = true
			itemStatus.Reason = fmt.Sprintf("上游工单 %s 不存在", dep.WorkItemID)
			res.AllSatisfied = false
			res.Failed = true
			failureParts = append(failureParts, fmt.Sprintf("%s/%s 不存在", filepath.Base(depWS), dep.WorkItemID))
			res.Items = append(res.Items, itemStatus)
			continue
		}

		itemStatus.Title = upDetail.Title
		upSnap, _ := InspectRun(ctx, wf, depWS, "", dep.WorkItemID)

		if upDetail.Status == workflow.WorkCancelled {
			itemStatus.Status = "cancelled"
			itemStatus.Failed = true
			itemStatus.Reason = fmt.Sprintf("上游工单 %s 已终止", dep.WorkItemID)
			res.AllSatisfied = false
			res.Failed = true
			failureParts = append(failureParts, fmt.Sprintf("%s/%s 已终止", filepath.Base(depWS), dep.WorkItemID))
			res.Items = append(res.Items, itemStatus)
			continue
		}

		if upDetail.Status == workflow.WorkDone {
			itemStatus.Status = "done"
			isSolo := upSnap != nil && upSnap.Run.Mode == "solo"
			policy := WorkspacePolicy{IsolationMode: upDetail.IsolationMode, DeliveryMode: upDetail.DeliveryMode}
			if isSolo && !policy.readOnly() && policy.DeliveryMode == workflow.DeliveryBranchRelease && upDetail.DeliveryRef == "" {
				res.AllSatisfied = false
				itemStatus.Reason = "等待上游工单完成发布分支"
				waitingParts = append(waitingParts, fmt.Sprintf("%s/%s（待交付分支）", filepath.Base(depWS), dep.WorkItemID))
				res.Items = append(res.Items, itemStatus)
				continue
			}

			hasWorktree := upSnap != nil && upSnap.Run.Worktree != nil && upSnap.Run.Worktree.Enabled
			// Older local_only runs completed in the isolated worktree without an integration gate.
			hasIntegrationGate := hasWorktree && upSnap.Run.Worktree.IntegrationNodeID != ""
			primaryDelivery := !isSolo || (!policy.readOnly() && policy.DeliveryMode == workflow.DeliveryMergeAndPush) ||
				(policy.integratesPrimary() && hasIntegrationGate)
			integrated := true
			pushed := false
			if primaryDelivery && hasWorktree {
				integrated = upSnap.Run.Worktree.Integrated
				commitSHA := strings.TrimSpace(upSnap.Run.Worktree.IntegratedCommit)
				if integrated && commitSHA != "" {
					gitSync := runner.ApplyCachedRemoteGitSync(runner.InspectBranchGitSync(depWS, upSnap.Run.Worktree.IntegratedBranch))
					pushed = runner.IsCommitPushed(gitSync.PrimaryWorktree, commitSHA, gitSync.RemoteRef)
					if req == "pushed" && gitSync.HasRemote && (!pushed || opts.RemoteSync.Force) {
						gitSync = runner.ReconcilePrimaryGitSync(ctx, gitSync, opts.RemoteSync)
						pushed = runner.IsCommitPushed(gitSync.PrimaryWorktree, commitSHA, gitSync.RemoteRef)
					}
				}
			} else if primaryDelivery && req == "pushed" {
				// Non-worktree done item: check primary repo has no unpushed commits.
				gitSync := runner.ApplyCachedRemoteGitSync(runner.InspectPrimaryGitSync(depWS))
				pushed = gitSync.RemoteRef != "" && gitSync.AheadCount == 0
				if gitSync.HasRemote && (!pushed || opts.RemoteSync.Force) {
					gitSync = runner.ReconcilePrimaryGitSync(ctx, gitSync, opts.RemoteSync)
					pushed = gitSync.RemoteRef != "" && gitSync.AheadCount == 0
				}
			}
			itemStatus.Pushed = pushed

			if !integrated {
				res.AllSatisfied = false
				itemStatus.Reason = "等待上游工单合入主分支"
				waitingParts = append(waitingParts, fmt.Sprintf("%s/%s（待合入）", filepath.Base(depWS), dep.WorkItemID))
			} else if req == "pushed" && !pushed {
				res.AllSatisfied = false
				itemStatus.Reason = "上游已完成，等待推送到远端"
				waitingParts = append(waitingParts, fmt.Sprintf("%s/%s（待推送）", filepath.Base(depWS), dep.WorkItemID))
			} else {
				itemStatus.Satisfied = true
			}
			res.Items = append(res.Items, itemStatus)
			continue
		}

		// Upstream is still in progress, blocked, paused, waiting, or idle.
		res.AllSatisfied = false
		switch {
		case upSnap != nil && upSnap.LiveProcess && upSnap.Run.Status == "waiting":
			itemStatus.Status = "waiting"
			itemStatus.Reason = "上游等待其前置依赖"
			waitingParts = append(waitingParts, fmt.Sprintf("%s/%s（等待依赖）", filepath.Base(depWS), dep.WorkItemID))
		case upSnap != nil && upSnap.LiveProcess:
			itemStatus.Status = "running"
			itemStatus.Reason = "上游执行中"
			waitingParts = append(waitingParts, fmt.Sprintf("%s/%s（执行中）", filepath.Base(depWS), dep.WorkItemID))
		case upDetail.Status == workflow.WorkMergePending:
			itemStatus.Status = string(workflow.WorkMergePending)
			itemStatus.Reason = "等待上游工单合入主分支"
			waitingParts = append(waitingParts, fmt.Sprintf("%s/%s（待合入）", filepath.Base(depWS), dep.WorkItemID))
		case upDetail.Status == workflow.WorkBlocked || (upSnap != nil && (upSnap.Run.Status == "blocked" || upSnap.Run.Status == "failed" || upSnap.Run.Status == "human-gate")):
			itemStatus.Status = "blocked"
			itemStatus.Reason = "上游已阻塞"
			waitingParts = append(waitingParts, fmt.Sprintf("%s/%s（已阻塞）", filepath.Base(depWS), dep.WorkItemID))
		case upSnap != nil && (upSnap.Run.Status == "stopped" || upSnap.Run.Status == "crashed" || upSnap.Run.Status == "running"):
			itemStatus.Status = "paused"
			itemStatus.Reason = "上游已暂停"
			waitingParts = append(waitingParts, fmt.Sprintf("%s/%s（已暂停）", filepath.Base(depWS), dep.WorkItemID))
		default:
			itemStatus.Status = "idle"
			itemStatus.Reason = "上游待开始"
			waitingParts = append(waitingParts, fmt.Sprintf("%s/%s（待开始）", filepath.Base(depWS), dep.WorkItemID))
		}
		res.Items = append(res.Items, itemStatus)
	}

	if res.Failed {
		res.FailureNote = "前置依赖失败：" + strings.Join(failureParts, "；")
	}
	if len(waitingParts) > 0 {
		res.WaitNote = "等待前置依赖：" + strings.Join(waitingParts, "、")
	}
	return res
}

// waitForWorkItemDependencies pauses a run in "waiting" status (before worktree creation)
// until all upstream dependencies are satisfied, a dependency fails/cancels, or stop is requested.
func waitForWorkItemDependencies(
	ctx context.Context,
	wf *workflow.SQLiteService,
	db *sql.DB,
	run *RunRecord,
	workspaceRoot string,
	deps []workflow.WorkItemDependency,
	sleepFn func(ctx context.Context, d time.Duration) error,
	nowFn func() time.Time,
) (proceed bool, finalNote string) {
	if len(deps) == 0 {
		return true, ""
	}
	pollInterval := 3 * time.Second
	if sleepFn == nil {
		sleepFn = func(c context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-c.Done():
				return c.Err()
			case <-t.C:
				return nil
			}
		}
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	lastSummary := ""
	for {
		if ctx.Err() != nil {
			run.Status = "stopped"
			run.StopReason = "context-cancelled"
			return false, "run cancelled while waiting for dependencies"
		}
		if fresh, err := loadRun(ctx, db, run.ID); err == nil && fresh != nil && fresh.StopRequested {
			run.StopRequested = true
			run.StopReason = fresh.StopReason
			run.Status = "stopped"
			return false, fmt.Sprintf("stopped while waiting for dependencies: %s", fresh.StopReason)
		}

		eval := EvaluateWorkItemDependencies(ctx, wf, workspaceRoot, deps)
		if eval.AllSatisfied {
			run.Status = "running"
			run.SummaryText = "前置依赖已全部就绪，开始执行"
			run.UpdatedAt = nowFn().UTC().Format(time.RFC3339Nano)
			_ = updateRun(ctx, db, *run)
			return true, ""
		}
		if eval.Failed {
			run.Status = "blocked"
			run.SummaryText = eval.FailureNote
			run.UpdatedAt = nowFn().UTC().Format(time.RFC3339Nano)
			_ = updateRun(ctx, db, *run)
			_, _ = wf.SetWorkItemStatus(context.WithoutCancel(ctx), workspaceRoot, run.WorkItemID, workflow.WorkBlocked, true)
			return false, eval.FailureNote
		}

		if run.Status != "waiting" || eval.WaitNote != lastSummary {
			run.Status = "waiting"
			run.SummaryText = eval.WaitNote
			run.UpdatedAt = nowFn().UTC().Format(time.RFC3339Nano)
			_ = updateRun(ctx, db, *run)
			lastSummary = eval.WaitNote
		}

		if err := sleepFn(ctx, pollInterval); err != nil {
			run.Status = "stopped"
			run.StopReason = "context-cancelled"
			return false, "run cancelled while waiting for dependencies"
		}
	}
}
