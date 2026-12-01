package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

const integrationIterationBudget = 2

type soloVerification struct {
	executor runner.ReceiptExecutor
	input    runner.ReceiptExecInput
}

func (v soloVerification) run(ctx context.Context, node workflow.TaskNode) (runner.ReceiptExecOutput, error) {
	in := v.input
	in.NodeID = node.ID
	in.Command = node.VerifySpec.Command
	in.Args = node.VerifySpec.Args
	if rel := strings.TrimSpace(node.VerifySpec.CwdRel); rel != "" {
		in.ExecutionCwd = filepath.Join(in.ExecutionCwd, rel)
	}
	return v.executor.RunAndRecord(ctx, in)
}

type soloIntegrationResult struct {
	status      string
	reason      string
	primaryHead string
	receiptIDs  []string
}

// fastForwardSoloIntegration seals the exact SHA that passed the gates before
// touching the primary worktree. A retry can reuse verification only for that SHA.
func (s *SoloService) fastForwardSoloIntegration(
	ctx context.Context, db *sql.DB, run *RunRecord, verify soloVerification,
	node workflow.TaskNode, state runner.WorktreeCommitState, agentRefs []string,
) soloIntegrationResult {
	wt := run.Worktree
	receiptIDs := wt.IntegrationReceiptIDs
	if wt.IntegrationVerifiedHead != state.SourceHead {
		var err error
		receiptIDs, err = s.verifySoloIntegration(ctx, verify, node, state.Rebased)
		if err != nil {
			return soloIntegrationResult{status: "rejected", reason: err.Error(), receiptIDs: receiptIDs}
		}
	}
	for _, ref := range sanitizeEvidenceRefsForSubmit(agentRefs, receiptIDs).Refs {
		if err := workflow.ValidateEvidenceRef(ref); err != nil {
			return soloIntegrationResult{status: "rejected", reason: err.Error(), receiptIDs: receiptIDs}
		}
	}
	if len(receiptIDs) > 0 && wt.IntegrationVerifiedHead != state.SourceHead {
		checked, err := runner.InspectWorktreeForIntegration(*wt)
		if err != nil {
			return soloIntegrationResult{status: "rejected", reason: err.Error(), receiptIDs: receiptIDs}
		}
		if checked.SourceHead != state.SourceHead {
			return soloIntegrationResult{status: "rejected", reason: "source HEAD changed during integration verification", receiptIDs: receiptIDs}
		}
		if checked.Status != "ready" && checked.Status != "noop" {
			return soloIntegrationResult{status: "rejected", reason: checked.Reason, receiptIDs: receiptIDs}
		}
	}
	wt.IntegrationVerifiedHead = state.SourceHead
	wt.IntegrationReceiptIDs = receiptIDs
	if err := updateRun(ctx, db, *run); err != nil {
		return soloIntegrationResult{status: "rejected", reason: fmt.Sprintf("persist integration verification: %v", err), receiptIDs: receiptIDs}
	}

	result, err := runner.FastForwardPrimaryFromWorktree(ctx, wt.Path, state.SourceHead, run.WorkItemID)
	wt.IntegratedCommit = state.SourceHead
	wt.IntegratedMessage = result.CommitMessage
	wt.IntegratedBranch = result.PrimaryBranch
	wt.IntegrationError = result.Reason

	out := soloIntegrationResult{status: string(workflow.WorkMergePending), reason: result.Reason, primaryHead: result.PrimaryHeadBefore, receiptIDs: receiptIDs}
	if err != nil {
		out.reason = fmt.Sprintf("primary worktree fast-forward blocked: %v", err)
		wt.IntegrationError = out.reason
		return out
	}
	switch result.Status {
	case "stale-base":
		out.status = result.Status
		out.reason = fmt.Sprintf("%s. Rebase onto primary HEAD %s", result.Reason, result.PrimaryHeadBefore)
		wt.IntegrationError = out.reason
	case "integrated", "noop":
		wt.Integrated = true
		wt.IntegrationError = ""
		if err := updateRun(context.WithoutCancel(ctx), db, *run); err != nil {
			out.reason = fmt.Sprintf("persist fast-forward result: %v", err)
			wt.Integrated = false
			wt.IntegrationError = out.reason
			return out
		}
		out.status = "pass"
	}
	return out
}

func (s *SoloService) verifySoloIntegration(ctx context.Context, verify soloVerification, gate workflow.TaskNode, rebased bool) ([]string, error) {
	// The gate's own receipt is first so the DAG can check its VerifySpec at submission.
	nodes := []workflow.TaskNode{gate}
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
				nodes = append(nodes, node)
			}
		}
	}
	var receiptIDs []string
	for _, node := range nodes {
		if node.VerifySpec == nil {
			continue
		}
		rec, err := verify.run(ctx, node)
		if err != nil {
			return receiptIDs, fmt.Errorf("integration verification for node %s: %w", node.ID, err)
		}
		receiptIDs = append(receiptIDs, rec.ReceiptID)
		sealed, err := s.Workflow.VerifyReceipt(ctx, in.WorkspaceRoot, rec.ReceiptID, *node.VerifySpec)
		if err != nil {
			return receiptIDs, fmt.Errorf("verify receipt for node %s: %w", node.ID, err)
		}
		if !sealed.OK {
			return receiptIDs, fmt.Errorf("integration verification failed for node %s: %s\n%s", node.ID, sealed.Reason, rec.Record.OutputExcerpt)
		}
	}
	return receiptIDs, nil
}

func (s *SoloService) finishHostIntegration(
	ctx context.Context, workspaceRoot string, claimed *workflow.ClaimedCommand, result soloIntegrationResult,
) (workflow.AdvanceNodeResult, error) {
	in := workflow.SubmitNodeResultInput{
		WorkspaceRoot: workspaceRoot, WorkItemID: claimed.WorkItemID, NodeID: claimed.Node.ID,
		ExecutionToken: claimed.ExecutionToken, Status: result.status, Summary: result.reason,
		EvidenceRefs: result.receiptIDs,
		Handoff: &workflow.NodeHandoff{
			Status: result.status, Summary: result.reason, EvidenceRefs: result.receiptIDs,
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

func soloIntegrationPrompt(node workflow.TaskNode, state runner.WorktreeCommitState, feedback string) string {
	var b strings.Builder
	b.WriteString(`### Worktree integration
Work only in this isolated worktree. Review the changes from the completed business nodes, and stage their files while excluding .jtao/ (including any .jtao/ files already staged).
Run native git commit directly with the project hooks enabled. Never use --no-verify or disable hooks. Start with git commit without pre-reading hook or commit configuration or guessing rules. If Git or a hook rejects the commit, use its actual error to fix the issue and retry within this turn. If earlier work already left a clean commit, use it without creating an empty commit.
Check the primary branch's latest HEAD using read-only Git commands. If its HEAD has advanced, rebase only the task commits onto it from this worktree. Preserve both sides when resolving conflicts, finish the rebase, and rerun the affected verification commands. Leave a clean, linear commit history. Never run git push or git merge, and never modify the primary worktree. The host verifies and fast-forwards it after your success.
Return outcome "success" once the worktree is ready for the host.
`)
	fmt.Fprintf(&b, "\nSource HEAD: %s\nTask base: %s\nPrimary HEAD at host inspection: %s\n", state.SourceHead, state.Base, state.PrimaryHead)
	if feedback != "" {
		fmt.Fprintf(&b, "\nHost integration feedback: %s\n", feedback)
	} else if node.Handoff != nil && node.Handoff.Summary != "" {
		fmt.Fprintf(&b, "\nPrevious integration attempt: %s\n", node.Handoff.Summary)
	}
	return b.String()
}
