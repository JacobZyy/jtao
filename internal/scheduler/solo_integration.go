package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/verifyenv"
	"github.com/JacobZyy/jtao/internal/workflow"
)

const (
	integrationIterationBudget = 2
	maxHostRebaseRounds        = 5
)

var errIntegrationEnvironment = errors.New("integration verification environment error")

type soloIntegrationResult struct {
	status      string
	reason      string
	primaryHead string
	receiptIDs  []string
	approvalErr error
}

// fastForwardSoloIntegration seals the exact SHA that passed the gates before
// touching the primary worktree. A retry can reuse verification only for that SHA.
// When the primary branch or its remote upstream moved ahead without conflicts,
// it linearly rebases the worktree on the host and re-verifies in zero AI turns.
func (s *SoloService) fastForwardSoloIntegration(
	ctx context.Context, db *sql.DB, run *RunRecord, verify *hostVerification, policy WorkspacePolicy,
	node workflow.TaskNode, state runner.WorktreeCommitState, upstream runner.PrimaryUpstreamState, agentRefs []string,
) soloIntegrationResult {
	wt := run.Worktree
	wt.IntegrationStatus, wt.PrimaryHeadAtBlock, wt.IntegrationError = "", "", ""
	wt.ConflictFiles, wt.DirtyFiles = nil, nil
	for round := 0; round < maxHostRebaseRounds; round++ {
		if runner.WorktreeNeedsRebase(wt.Path, state, upstream) {
			rebaseRes := runner.RebaseWorktreeOntoTarget(wt.Path, state, upstream)
			switch rebaseRes.Status {
			case "rebased":
				refreshed, err := runner.InspectWorktreeForIntegrationWithUpstream(*wt, upstream)
				if err != nil {
					return soloIntegrationResult{status: "rejected", reason: err.Error(), primaryHead: state.PrimaryHead, receiptIDs: wt.IntegrationReceiptIDs}
				}
				if refreshed.Status == "noop" {
					return soloIntegrationResult{
						status:      "skipped",
						reason:      fmt.Sprintf("task changes already present in %s", rebaseRes.TargetRef),
						primaryHead: state.PrimaryHead,
						receiptIDs:  wt.IntegrationReceiptIDs,
					}
				}
				if refreshed.Status != "ready" {
					return soloIntegrationResult{status: "rejected", reason: refreshed.Reason, primaryHead: state.PrimaryHead, receiptIDs: wt.IntegrationReceiptIDs}
				}
				state = refreshed
				state.Rebased = true
			case "conflict":
				wt.IntegrationStatus, wt.PrimaryHeadAtBlock = "conflict", state.PrimaryHead
				wt.ConflictFiles = rebaseRes.ConflictFiles
				wt.IntegrationError = formatRebaseConflictFeedback(rebaseRes, state, upstream)
				return soloIntegrationResult{
					status:      "rebase-conflict",
					reason:      wt.IntegrationError,
					primaryHead: state.PrimaryHead,
					receiptIDs:  wt.IntegrationReceiptIDs,
				}
			case "failed":
				return soloIntegrationResult{
					status:      "rejected",
					reason:      rebaseRes.Detail,
					primaryHead: state.PrimaryHead,
					receiptIDs:  wt.IntegrationReceiptIDs,
				}
			}
		}

		receiptIDs := wt.IntegrationReceiptIDs
		if wt.IntegrationVerifiedHead != state.SourceHead {
			var err error
			receiptIDs, err = s.verifySoloIntegration(ctx, verify, &node, state.Rebased)
			if err != nil {
				if errors.Is(err, errStaleVerifyFailure) {
					if stale, ok := s.checkSoloApprovals(ctx, verify.input.WorkspaceRoot, run.WorkItemID, wt.Path, state.SourceHead).(*staleApprovals); ok {
						stale.base = state.Base
						return soloIntegrationResult{status: "needs-input", reason: err.Error(), approvalErr: stale, receiptIDs: receiptIDs}
					}
				}
				if errors.Is(err, errIntegrationEnvironment) {
					return soloIntegrationResult{status: "needs-input", reason: err.Error(), primaryHead: state.PrimaryHead, receiptIDs: receiptIDs}
				}
				return soloIntegrationResult{status: "rejected", reason: err.Error(), primaryHead: state.PrimaryHead, receiptIDs: receiptIDs}
			}
		}
		for _, ref := range sanitizeEvidenceRefsForSubmit(agentRefs, receiptIDs).Refs {
			if err := workflow.ValidateEvidenceRef(ref); err != nil {
				return soloIntegrationResult{status: "rejected", reason: err.Error(), primaryHead: state.PrimaryHead, receiptIDs: receiptIDs}
			}
		}
		if len(receiptIDs) > 0 && wt.IntegrationVerifiedHead != state.SourceHead {
			checked, err := runner.InspectWorktreeForIntegrationWithUpstream(*wt, upstream)
			if err != nil {
				return soloIntegrationResult{status: "rejected", reason: err.Error(), primaryHead: state.PrimaryHead, receiptIDs: receiptIDs}
			}
			if checked.SourceHead != state.SourceHead {
				return soloIntegrationResult{status: "rejected", reason: "source HEAD changed during integration verification", primaryHead: state.PrimaryHead, receiptIDs: receiptIDs}
			}
			if checked.Status != "ready" && checked.Status != "noop" {
				return soloIntegrationResult{status: "rejected", reason: checked.Reason, primaryHead: state.PrimaryHead, receiptIDs: receiptIDs}
			}
		}
		if err := s.checkSoloApprovals(ctx, verify.input.WorkspaceRoot, run.WorkItemID, wt.Path, state.SourceHead); err != nil {
			if stale, ok := err.(*staleApprovals); ok {
				stale.base = state.Base
				// Cache only the commands for this SHA. The approval check still
				// runs on every attempt, including after a read-only review.
				wt.IntegrationVerifiedHead = state.SourceHead
				wt.IntegrationReceiptIDs = receiptIDs
			}
			return soloIntegrationResult{status: "needs-input", reason: err.Error(), primaryHead: state.PrimaryHead, receiptIDs: receiptIDs, approvalErr: err}
		}
		wt.IntegrationVerifiedHead = state.SourceHead
		wt.IntegrationReceiptIDs = receiptIDs
		if err := updateRun(ctx, db, *run); err != nil {
			return soloIntegrationResult{status: "rejected", reason: fmt.Sprintf("persist integration verification: %v", err), primaryHead: state.PrimaryHead, receiptIDs: receiptIDs}
		}

		expectedPrimary := ""
		upstreamHead := ""
		if upstream.BehindCount > 0 && upstream.Diverged && upstream.UpstreamHead != "" {
			expectedPrimary = state.PrimaryHead
			upstreamHead = upstream.UpstreamHead
		}
		var result runner.IntegrateWorktreeResult
		var advanceErr error
		if policy.publish {
			result, advanceErr = runner.AdvancePublishFromWorktree(ctx, wt.Path, state.SourceHead, run.WorkItemID)
		} else {
			result, advanceErr = runner.AdvancePrimaryFromWorktree(ctx, wt.Path, state.SourceHead, run.WorkItemID, expectedPrimary, upstreamHead)
		}

		wt.IntegratedCommit = state.SourceHead
		wt.IntegratedMessage = result.CommitMessage
		wt.IntegratedBranch = result.PrimaryBranch
		wt.IntegrationError = result.Reason
		wt.IntegrationStatus, wt.PrimaryHeadAtBlock = result.Status, result.PrimaryHeadBefore
		if result.Status == "dirty-primary" {
			wt.DirtyFiles = result.DirtyFiles
		}

		out := soloIntegrationResult{status: string(workflow.WorkMergePending), reason: result.Reason, primaryHead: result.PrimaryHeadBefore, receiptIDs: receiptIDs}
		if advanceErr != nil {
			out.reason = fmt.Sprintf("primary worktree fast-forward blocked: %v", advanceErr)
			wt.IntegrationError = out.reason
			return out
		}
		switch result.Status {
		case "stale-base":
			if round+1 < maxHostRebaseRounds {
				upstream = policy.integrationUpstream(ctx, verify.input.WorkspaceRoot)
				refreshed, inspectErr := runner.InspectWorktreeForIntegrationWithUpstream(*wt, upstream)
				if inspectErr == nil && refreshed.Status == "ready" {
					state = refreshed
					wt.IntegrationStatus, wt.PrimaryHeadAtBlock, wt.IntegrationError = "", "", ""
					continue
				}
			}
			out.status = result.Status
			out.reason = fmt.Sprintf("%s. Rebase onto primary HEAD %s", result.Reason, result.PrimaryHeadBefore)
			wt.IntegrationError = out.reason
			return out
		case "integrated", "noop":
			wt.Integrated = true
			wt.PrimaryHeadAtBlock = ""
			wt.IntegrationError = ""
			if err := updateRun(context.WithoutCancel(ctx), db, *run); err != nil {
				out.reason = fmt.Sprintf("persist fast-forward result: %v", err)
				wt.Integrated = false
				wt.IntegrationError = out.reason
				return out
			}
			out.status = "pass"
			return out
		default:
			return out
		}
	}
	return soloIntegrationResult{
		status:      string(workflow.WorkMergePending),
		reason:      fmt.Sprintf("primary HEAD kept advancing across %d host rebase rounds", maxHostRebaseRounds),
		primaryHead: state.PrimaryHead,
		receiptIDs:  wt.IntegrationReceiptIDs,
	}
}

func formatRebaseConflictFeedback(rebaseRes runner.WorktreeRebaseResult, state runner.WorktreeCommitState, upstream runner.PrimaryUpstreamState) string {
	var b strings.Builder
	if upstream.BehindCount > 0 && upstream.UpstreamHead != "" {
		fmt.Fprintf(&b, "Host auto-rebase hit a conflict. Rebase onto upstream %s (%s)", upstream.UpstreamRef, upstream.UpstreamHead)
		if upstream.Diverged && state.PrimaryHead != "" {
			fmt.Fprintf(&b, " (preserving unpushed primary HEAD %s)", state.PrimaryHead)
		}
		b.WriteByte('.')
	} else {
		fmt.Fprintf(&b, "Host auto-rebase hit a conflict. Rebase onto primary HEAD %s.", state.PrimaryHead)
	}
	for _, f := range rebaseRes.ConflictFiles {
		fmt.Fprintf(&b, "\nMerge conflict in %s", f)
	}
	if detail := strings.TrimSpace(rebaseRes.Detail); detail != "" {
		fmt.Fprintf(&b, "\n%s", detail)
	}
	return b.String()
}

var errStaleVerifyFailure = errors.New("upstream verification failed")

func (s *SoloService) verifySoloIntegration(ctx context.Context, verify *hostVerification, gate *workflow.TaskNode, rebased bool) ([]string, error) {
	// The gate's own receipt is first so the DAG can check its VerifySpec at submission.
	nodes := []*workflow.TaskNode{gate}
	in := verify.input
	if rebased {
		detail, err := s.Workflow.GetWorkItem(ctx, in.WorkspaceRoot, in.WorkItemID)
		if err != nil {
			return nil, err
		}
		if detail == nil {
			return nil, fmt.Errorf("work item not found: %s", in.WorkItemID)
		}
		for _, node := range detail.Nodes {
			if node.ID != gate.ID {
				nodes = append(nodes, &node)
			}
		}
	}
	var receiptIDs []string
	for _, node := range nodes {
		if node.VerifySpec == nil {
			continue
		}
		check, err := verify.runForClaim(ctx, node, gate)
		if err != nil {
			return receiptIDs, fmt.Errorf("integration verification for node %s: %w", node.ID, err)
		}
		receiptIDs = append(receiptIDs, check.ids...)
		if check.environmentError() {
			return receiptIDs, fmt.Errorf("%w for node %s: %s", errIntegrationEnvironment, node.ID, check.Reason)
		}
		if !check.OK {
			if node.ID != gate.ID && node.NodeKind == workflow.NodeKindVerify && check.FailureKind == verifyenv.Business {
				return receiptIDs, fmt.Errorf("%w for node %s: %s", errStaleVerifyFailure, node.ID, check.Reason)
			}
			return receiptIDs, fmt.Errorf("integration verification failed for node %s: %s", node.ID, check.Reason)
		}
		if node.ID != gate.ID && node.NodeKind == workflow.NodeKindVerify {
			if err := s.Workflow.RecordIntegrationVerification(ctx, in.WorkspaceRoot, in.WorkItemID, *node, check.ReceiptVerifyResult); err != nil {
				return receiptIDs, err
			}
		}
	}
	return receiptIDs, nil
}

func (s *SoloService) finishHostIntegration(
	ctx context.Context, workspaceRoot string, claimed *workflow.ClaimedCommand, result soloIntegrationResult, findings []string,
) (workflow.AdvanceNodeResult, error) {
	in := workflow.SubmitNodeResultInput{
		WorkspaceRoot: workspaceRoot, WorkItemID: claimed.WorkItemID, NodeID: claimed.Node.ID,
		ExecutionToken: claimed.ExecutionToken, Status: result.status, Summary: result.reason,
		EvidenceRefs: result.receiptIDs,
		Handoff: &workflow.NodeHandoff{
			Status: result.status, Summary: result.reason, EvidenceRefs: result.receiptIDs, Findings: findings,
		},
	}
	if result.status == "skipped" {
		return s.Workflow.SkipIntegrationNode(ctx, in)
	}
	if claimed.Node.VerifySpec != nil && len(result.receiptIDs) > 0 {
		in.ReceiptID = result.receiptIDs[0]
	}
	return s.Workflow.SubmitNodeResult(ctx, in)
}

// Both host-only and agent-assisted integration finish here, while this run
// still holds the work-item lease and after the last verification has exited.
func (s *SoloService) finalizeSoloWorktree(ctx context.Context, db *sql.DB, workspaceRoot string, run RunRecord, activeProcess bool, releaseRef string) (runner.WorktreeHandle, error) {
	wt := *run.Worktree
	if run.Status == "done" && (wt.Integrated || releaseRef != "") {
		wt.Preserved = true
		if run.Mode != "solo" || wt.OwnerRunID != run.ID || (wt.IntegrationNodeID == "" && releaseRef == "") {
			wt.CleanupReason = "unowned-worktree"
			return wt, nil
		}
		if ctx.Err() != nil || run.StopRequested {
			wt.CleanupReason = "status-stopped"
			return wt, nil
		}
		// Check just this run and its lease. A resumed or stopped worker may
		// have superseded our in-memory record during the final turn.
		var idle bool
		err := db.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM runs r JOIN work_items w ON w.id = r.work_item_id
				JOIN run_leases l ON l.lease_key = 'workitem:' || w.id AND l.run_id = r.id
				WHERE r.id = ? AND w.id = ? AND w.status = 'done' AND r.stop_requested = 0
				AND l.owner_pid = ? AND json_extract(r.worktree_json, '$.path') = ?
				AND NOT EXISTS (SELECT 1 FROM run_turns WHERE run_id = r.id AND phase_state = 'started')
			)`, run.ID, run.WorkItemID, os.Getpid(), wt.Path).Scan(&idle)
		if err != nil || !idle || activeProcess {
			wt.CleanupReason = "active-worktree"
			return wt, err
		}
		done, err := s.Workflow.SetWorkItemStatus(ctx, workspaceRoot, run.WorkItemID, workflow.WorkDone, false)
		if err != nil || done.Status != workflow.WorkDone || done.IsActive {
			wt.CleanupReason = "completion-check-failed"
			return wt, err
		}
	}
	if releaseRef != "" {
		return s.Worktree.FinalizeWithOptions(workspaceRoot, wt, runner.WorktreeCleanupOptions{Status: run.Status, DeliveryState: string(workflow.DeliveryReadyForRelease), DeliveryRef: releaseRef})
	}
	return s.Worktree.Finalize(workspaceRoot, wt, run.Status, true, true)
}

func (s *SoloService) finishSoloBranchRelease(ctx context.Context, workspaceRoot string, run RunRecord, title string) (string, error) {
	cwd := runner.ResolveExecutionCwd(workspaceRoot, run.Worktree)
	if err := s.checkSoloApprovals(ctx, workspaceRoot, run.WorkItemID, cwd, ""); err != nil {
		return "", err
	}
	var branch string
	var err error
	if run.Worktree != nil && run.Worktree.Enabled {
		branch, err = runner.CommitWorktreeRelease(*run.Worktree, run.WorkItemID, title)
	} else {
		branch, err = runner.CurrentGitBranch(workspaceRoot)
	}
	if err != nil {
		return "", err
	}
	if err := s.checkSoloApprovals(ctx, workspaceRoot, run.WorkItemID, cwd, "HEAD"); err != nil {
		return "", err
	}
	return branch, s.Workflow.MarkWorkItemReadyForRelease(ctx, workspaceRoot, run.WorkItemID, branch)
}

func (p WorkspacePolicy) soloIntegrationPrompt(node workflow.TaskNode, state runner.WorktreeCommitState, feedback string) string {
	rebaseRule := "Branch divergence (local primary or remote upstream ahead): rebase linearly onto the target HEAD, preserving any unpushed primary commits."
	if p.DeliveryMode == workflow.DeliveryLocalOnly {
		rebaseRule = "Rebase only the task commits onto the local primary HEAD. Do not fetch, pull, or rebase onto a remote-tracking branch."
	}
	var b strings.Builder
	b.WriteString(`### Worktree integration
Work only in this isolated worktree. Review the changes from the completed business nodes, and stage their files while excluding .jtao/ (including any .jtao/ files already staged).
Run native git commit directly with the project hooks enabled. Never use --no-verify or disable hooks. Start with git commit without pre-reading hook or commit configuration or guessing rules. If Git or a hook rejects the commit, use its actual error to fix the issue and retry within this turn. If earlier work already left a clean commit, use it without creating an empty commit.
Check the primary branch's latest HEAD using read-only Git commands. If its HEAD has advanced, rebase only the task commits onto it from this worktree. Preserve both sides when resolving conflicts, finish the rebase, and rerun the affected verification commands. Leave a clean, linear commit history. Never run git push or git merge, and never modify the primary worktree. The host verifies and fast-forwards it after your success.

Autonomously resolve ALL technical integration issues within this worktree:
- Git/commitlint/lint/format hook rejections: fix the commit message or code/formatting issue and retry.
- ` + rebaseRule + `
- Non-conflicting or mechanical merge conflicts: unrelated files, adjacent lines, imports/exports, routes/registries, lockfiles, formatting, test additions, or upstream signature/type changes — inspect both sides (` + "`git log`" + `/` + "`git show`" + `), preserve both sides' behavior, run ` + "`git rebase --continue`" + `, and re-run verification commands.

ONLY stop with outcome "blocked" and ` + "`selfReport.blockerKind: \"needs-input\"`" + ` when you encounter a genuine, mutually exclusive business-logic contradiction where both sides intentionally alter the exact same business rule in incompatible ways (for example, side A changed a condition to ` + "`A == B`" + ` while side B changed the exact same condition to ` + "`A != B`" + `) and preserving both is impossible. Before returning "needs-input", run ` + "`git rebase --abort`" + ` so the worktree stays clean, and put both sides' conflicting business rules, commit SHAs, and file paths in ` + "`selfReport.blockedReason`" + `.

Return outcome "success" once the worktree is ready for the host.
`)
	fmt.Fprintf(&b, "\nSource HEAD: %s\nTask base: %s\nPrimary HEAD at host inspection: %s\n", state.SourceHead, state.Base, state.PrimaryHead)
	if state.UpstreamBehind > 0 && state.UpstreamHead != "" {
		fmt.Fprintf(&b, "Remote upstream ref: %s (%s, %d commit(s) ahead of primary HEAD; diverged=%v)\n",
			state.UpstreamRef, state.UpstreamHead, state.UpstreamBehind, state.UpstreamDiverged)
		if state.UpstreamDiverged {
			fmt.Fprintf(&b, "Note: primary HEAD and %s have diverged. Rebase both any unpushed primary commits (%s..%s) and the task commits linearly onto %s so the host can advance the primary branch cleanly.\n",
				state.UpstreamRef, state.Base, state.PrimaryHead, state.UpstreamHead)
		} else {
			fmt.Fprintf(&b, "Note: remote upstream %s is ahead of primary HEAD. Rebase the task commits onto %s.\n",
				state.UpstreamRef, state.UpstreamHead)
		}
	}
	if feedback != "" {
		fmt.Fprintf(&b, "\nHost integration feedback: %s\n", feedback)
	} else if node.Handoff != nil && node.Handoff.Summary != "" {
		fmt.Fprintf(&b, "\nPrevious integration attempt: %s\n", node.Handoff.Summary)
	}
	return b.String()
}
