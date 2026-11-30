package scheduler

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

const maxConflictResolveAttempts = 2

func (s *SoloService) integrateWorktreeWithAutoResolve(
	ctx context.Context,
	workspaceRoot string,
	run *RunRecord,
	ag runner.AgentRunner,
	receiptExec runner.ReceiptExecutor,
	sessionID string,
	turnTimeout time.Duration,
) (runner.IntegrateWorktreeResult, error) {
	persistCtx := context.WithoutCancel(ctx)
	detail, _ := s.Workflow.GetWorkItem(persistCtx, workspaceRoot, run.WorkItemID)
	workTitle := run.WorkItemID
	workObjective := ""
	if detail != nil {
		if strings.TrimSpace(detail.Title) != "" {
			workTitle = detail.Title
		}
		workObjective = strings.TrimSpace(detail.Objective)
	}

	var lastRes runner.IntegrateWorktreeResult
	for resolveAttempt := 0; resolveAttempt <= maxConflictResolveAttempts; resolveAttempt++ {
		intRes, intErr := runner.IntegrateWorktree(persistCtx, runner.IntegrateWorktreeInput{
			WorkspaceRoot: workspaceRoot,
			Worktree:      *run.Worktree,
			WorkItemID:    run.WorkItemID,
			Title:         workTitle,
		})
		if intErr != nil || intRes.Status != "conflict" {
			return intRes, intErr
		}
		lastRes = intRes

		// Do not attempt AI conflict resolution if attempts exhausted, context cancelled, or no runner.
		if resolveAttempt >= maxConflictResolveAttempts || ag == nil || ctx.Err() != nil {
			return lastRes, nil
		}

		sourceDir := strings.TrimSpace(run.Worktree.Path)
		ontoCommit := strings.TrimSpace(intRes.PrimaryHeadBefore)
		sourceHead := strings.TrimSpace(intRes.CommitSHA)
		if sourceDir == "" || ontoCommit == "" || sourceHead == "" {
			return lastRes, nil
		}

		// Lock is NOT held here: resolve conflict strictly inside the isolated worktree.
		alreadyClean, conflictFiles, startErr := runner.StartRebaseForResolution(
			sourceDir,
			ontoCommit,
			run.Worktree.InitialHead,
			sourceHead,
		)
		if startErr != nil {
			_ = runner.AbortAndResetWorktree(sourceDir, sourceHead)
			lastRes.Reason = fmt.Sprintf("%s; auto-resolve start failed: %v", lastRes.Reason, startErr)
			return lastRes, nil
		}
		if len(conflictFiles) == 0 {
			conflictFiles = intRes.ConflictFiles
		}

		if !alreadyClean {
			prompt := buildRebaseConflictPrompt(workTitle, workObjective, intRes.PrimaryBranch, ontoCommit, conflictFiles, resolveAttempt+1)
			timeout := turnTimeout
			if timeout <= 0 {
				timeout = 10 * time.Minute
			}
			turnRes, runErr := ag.RunTurn(ctx, runner.RunTurnInput{
				WorkspaceRoot: workspaceRoot,
				ExecutionCwd:  sourceDir,
				SessionID:     sessionID,
				WorkItemID:    run.WorkItemID,
				UserPrompt:    prompt,
				OutputSchema:  soloTurnOutputSchema,
				Timeout:       timeout,
				Offload:       s.offloadHook(),
			})
			outcome, _, summary, selfReport, _, _ := interpretTurnResult(turnRes, runErr)
			if runErr != nil || outcome != OutcomeSuccess {
				_ = runner.AbortAndResetWorktree(sourceDir, sourceHead)
				detailReason := strings.TrimSpace(selfReport.BlockedReason)
				if detailReason == "" {
					detailReason = strings.TrimSpace(summary)
				}
				if detailReason != "" {
					lastRes.Reason = fmt.Sprintf("%s; auto-resolve stopped: %s", lastRes.Reason, detailReason)
				}
				return lastRes, nil
			}
		}

		// Host Gate #1: rebase finished, worktree clean, and new HEAD descends from ontoCommit.
		newHead, verifyErr := runner.VerifyRebaseResolved(sourceDir, ontoCommit)
		if verifyErr != nil {
			_ = runner.AbortAndResetWorktree(sourceDir, sourceHead)
			lastRes.Reason = fmt.Sprintf("%s; auto-resolve gate failed: %v", lastRes.Reason, verifyErr)
			return lastRes, nil
		}

		// Host Gate #2: re-run all WorkItem node VerifySpecs inside the isolated worktree.
		if detail != nil {
			if err := verifyWorkItemSpecsAfterConflictResolve(ctx, receiptExec, workspaceRoot, sourceDir, run, sessionID, detail.Nodes); err != nil {
				_ = runner.AbortAndResetWorktree(sourceDir, sourceHead)
				lastRes.Reason = fmt.Sprintf("%s; post-conflict verification failed: %v", lastRes.Reason, err)
				return lastRes, nil
			}
		}

		// Update worktree base & head so the next IntegrateWorktree pass fast-forwards cleanly.
		run.Worktree.InitialHead = ontoCommit
		run.Worktree.IntegratedCommit = newHead
	}
	return lastRes, nil
}

func verifyWorkItemSpecsAfterConflictResolve(
	ctx context.Context,
	receiptExec runner.ReceiptExecutor,
	workspaceRoot string,
	worktreeDir string,
	run *RunRecord,
	sessionID string,
	nodes []workflow.TaskNode,
) error {
	seen := make(map[string]struct{})
	for _, n := range nodes {
		if n.VerifySpec == nil || strings.TrimSpace(n.VerifySpec.Command) == "" {
			continue
		}
		sig := n.VerifySpec.CwdRel + "::" + n.VerifySpec.Command + "::" + strings.Join(n.VerifySpec.Args, "\x00")
		if _, dup := seen[sig]; dup {
			continue
		}
		seen[sig] = struct{}{}

		verifyCwd := worktreeDir
		if rel := strings.TrimSpace(n.VerifySpec.CwdRel); rel != "" {
			verifyCwd = filepath.Join(worktreeDir, rel)
		}
		recOut, recErr := receiptExec.RunAndRecord(ctx, runner.ReceiptExecInput{
			WorkspaceRoot: workspaceRoot,
			ExecutionCwd:  verifyCwd,
			WorkItemID:    run.WorkItemID,
			NodeID:        n.ID,
			RunID:         run.ID,
			SessionID:     sessionID,
			Command:       n.VerifySpec.Command,
			Args:          n.VerifySpec.Args,
		})
		if recErr != nil {
			return fmt.Errorf("node %s verify command error: %w", n.ID, recErr)
		}
		if recOut.Record.TimedOut {
			return fmt.Errorf("node %s verify command timed out", n.ID)
		}
		if recOut.Record.ExitCode != n.VerifySpec.ExpectedExitCode {
			return fmt.Errorf("node %s verify command exited %d (want %d): %s",
				n.ID, recOut.Record.ExitCode, n.VerifySpec.ExpectedExitCode, strings.TrimSpace(recOut.Record.OutputExcerpt))
		}
	}
	return nil
}

func buildRebaseConflictPrompt(workTitle, workObjective, primaryBranch, ontoCommit string, conflictFiles []string, attempt int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## jtao Rebase Conflict Resolution (Attempt %d/%d)\n\n", attempt, maxConflictResolveAttempts)
	fmt.Fprintf(&b, "You are inside an isolated git worktree currently paused mid-`git rebase --onto %s` for branch `%s`.\n", ontoCommit, primaryBranch)
	fmt.Fprintf(&b, "- WorkItem Title: %s\n", workTitle)
	if workObjective != "" {
		fmt.Fprintf(&b, "- WorkItem Objective: %s\n", workObjective)
	}
	if len(conflictFiles) > 0 {
		fmt.Fprintf(&b, "- Conflicted files:\n")
		for _, f := range conflictFiles {
			fmt.Fprintf(&b, "  - `%s`\n", f)
		}
	}
	b.WriteString("\n### Strict Rules\n")
	b.WriteString("1. Inspect the conflict markers in the conflicted files ONLY. Preserve the intended behavior of BOTH the upstream primary branch changes and this WorkItem's changes — never blindly discard one side.\n")
	b.WriteString("2. If you detect a major semantic/architectural conflict that cannot be safely reconciled automatically, immediately run `git rebase --abort` and return `outcome: \"blocked\"` with `selfReport.blockerKind: \"needs-input\"` and a clear `selfReport.blockedReason`.\n")
	b.WriteString("3. Otherwise, resolve all conflict markers cleanly, run `git add <resolved_files>`, and run `GIT_EDITOR=true git rebase --continue` until `git status` shows no rebase in progress and a clean working tree.\n")
	b.WriteString("4. Do NOT run `git push` and do NOT touch any directory outside this isolated worktree. The host will re-run all verification commands before integrating.\n")
	b.WriteString("\nReturn a single JSON object matching the required turn schema.\n")
	return b.String()
}
