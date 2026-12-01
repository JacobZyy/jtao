package scheduler

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

type stubAgentRunner struct {
	fn func(ctx context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error)
}

func (s stubAgentRunner) ID() string { return "codex" }

func (s stubAgentRunner) CheckReadiness() runner.ReadinessCheck {
	return runner.ReadinessCheck{OK: true, Provider: "codex"}
}

func (s stubAgentRunner) RunTurn(ctx context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
	return s.fn(ctx, in)
}

func TestSoloPermissionBlockerStopsWithoutBlindRetryAndPersistsBlocker(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	ws := t.TempDir()
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-perm-block",
		Title:         "Permission Blocker",
		Objective:     "Should halt on first permission blocker",
		Nodes: []workflow.TaskNode{
			{ID: "n1", Title: "Modify external repo", Role: "implementer", MaxRetries: 2},
		},
	}); err != nil {
		t.Fatal(err)
	}

	calls := 0
	mockRunner := stubAgentRunner{
		fn: func(_ context.Context, _ runner.RunTurnInput) (runner.RunTurnResult, error) {
			calls++
			return runner.RunTurnResult{
				ExitCode: 0,
				ParsedJSON: map[string]any{
					"outcome":      "blocked",
					"summary":      "patch verified in /tmp",
					"nextAction":   "split backend task into backend workspace",
					"evidenceRefs": []any{},
					"filesTouched": []any{},
					"selfReport": map[string]any{
						"progressMade":  false,
						"blockedReason": "target backend repo is outside writable sandbox",
						"blockerKind":   "permission",
						"summary":       "cannot write external repo",
					},
				},
			}, nil
		},
	}

	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:   ws,
		WorkItemID:      "wi-perm-block",
		Provider:        "codex",
		DisableWorktree: true,
		RunnerOverride:  mockRunner,
	})
	if err != nil {
		t.Fatalf("Solo Run returned unexpected error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected exactly 1 turn (zero blind retry on permission blocker), got %d", calls)
	}
	if res.Run.Status != "blocked" {
		t.Fatalf("expected run status=blocked, got %q", res.Run.Status)
	}
	detail, err := wf.GetWorkItem(ctx, ws, "wi-perm-block")
	if err != nil || detail == nil {
		t.Fatalf("load work item: %v", err)
	}
	if detail.Status != workflow.WorkBlocked {
		t.Fatalf("expected work item status=blocked, got %q", detail.Status)
	}
	if detail.Nodes[0].Handoff == nil || len(detail.Nodes[0].Handoff.Blockers) == 0 ||
		!strings.Contains(detail.Nodes[0].Handoff.Blockers[0], "outside writable sandbox") {
		t.Fatalf("expected blockedReason persisted in handoff.Blockers, got %+v", detail.Nodes[0].Handoff)
	}
	if len(detail.Nodes[0].Handoff.NextSteps) == 0 ||
		!strings.Contains(detail.Nodes[0].Handoff.NextSteps[0], "backend workspace") {
		t.Fatalf("expected nextAction persisted in handoff.NextSteps, got %+v", detail.Nodes[0].Handoff)
	}
}

func TestSoloWaitsForUpstreamWorkItemDependencyBeforeRunning(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	wsUp := t.TempDir()
	wsDown := t.TempDir()

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: wsUp,
		ID:            "wi-backend",
		Title:         "Backend Contract",
		Objective:     "Add field",
		Nodes: []workflow.TaskNode{
			{ID: "b1", Title: "Add DTO field", Role: "implementer"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: wsDown,
		ID:            "wi-frontend",
		Title:         "Frontend Sync",
		Objective:     "Consume DTO field",
		DependsOn: []workflow.WorkItemDependency{
			{WorkspaceRoot: wsUp, WorkItemID: "wi-backend", Require: "done"},
		},
		Nodes: []workflow.TaskNode{
			{ID: "f1", Title: "Sync and render", Role: "implementer"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	polls := 0
	mockRunner := stubAgentRunner{
		fn: func(_ context.Context, _ runner.RunTurnInput) (runner.RunTurnResult, error) {
			return runner.RunTurnResult{
				ExitCode: 0,
				ParsedJSON: map[string]any{
					"outcome":      "success",
					"summary":      "frontend updated",
					"nextAction":   "",
					"evidenceRefs": []any{"file:src/app.tsx"},
					"filesTouched": []any{"src/app.tsx"},
					"selfReport": map[string]any{
						"progressMade":  true,
						"blockedReason": "",
						"blockerKind":   "none",
						"summary":       "done",
					},
				},
			}, nil
		},
	}

	svc := &SoloService{
		Workflow: wf,
		SleepFunc: func(_ context.Context, _ time.Duration) error {
			polls++
			if polls == 1 {
				// Simulate upstream completing during the first wait poll.
				claimed, err := wf.ClaimNode(ctx, wsUp, "wi-backend", "b1")
				if err != nil {
					return err
				}
				_, err = wf.SubmitNodeResult(ctx, workflow.SubmitNodeResultInput{
					WorkspaceRoot:  wsUp,
					WorkItemID:     "wi-backend",
					NodeID:         "b1",
					ExecutionToken: claimed.ExecutionToken,
					Status:         "pass",
					Summary:        "backend done",
					EvidenceRefs:   []string{"file:dto.java"},
				})
				return err
			}
			return nil
		},
	}

	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:   wsDown,
		WorkItemID:      "wi-frontend",
		Provider:        "codex",
		DisableWorktree: true,
		RunnerOverride:  mockRunner,
	})
	if err != nil {
		t.Fatalf("downstream Solo Run error: %v", err)
	}
	if polls < 1 {
		t.Fatalf("expected downstream run to wait at least 1 poll cycle before upstream finished")
	}
	if res.Run.Status != "done" || res.WorkItem.Status != workflow.WorkDone {
		t.Fatalf("expected downstream run done after upstream finished, got run=%q wi=%q", res.Run.Status, res.WorkItem.Status)
	}
}

func TestSoloIntegrationRetriesConcurrentStaleBaseAndVerifiesRebasedCommit(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	repo := initSoloGitRepo(t)
	writeSoloFile(t, repo, "shared.txt", "line1\n")
	soloGit(t, repo, "add", "shared.txt")
	soloGit(t, repo, "commit", "-m", "add shared file")
	base := soloGit(t, repo, "rev-parse", "HEAD")
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		ID:            "wi-conflict-auto",
		Title:         "Auto Resolve Rebase Conflict",
		Nodes: []workflow.TaskNode{{
			ID:    "n1",
			Title: "Update shared.txt",
			VerifySpec: &workflow.VerifyCommandSpec{
				Command: "sh",
				Args:    []string{"-c", "grep -qx line2 shared.txt || { echo 'feature line missing'; exit 1; }"},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	calls := 0
	var primaryHead string
	mockRunner := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		wt := in.ExecutionCwd
		switch calls {
		case 1:
			writeSoloFile(t, wt, "shared.txt", "line1\nline2\n")
			return soloSuccess("added line2", "file:shared.txt")
		case 2:
			if !strings.Contains(in.UserPrompt, "Primary HEAD at host inspection: "+base) {
				t.Fatalf("expected original primary HEAD before the concurrent advance: %s", in.UserPrompt)
			}
			soloGit(t, wt, "add", "shared.txt")
			soloGit(t, wt, "commit", "-m", "feat: add line2")
			// Advance primary after the integrator was scheduled.
			writeSoloFile(t, repo, "shared.txt", "line1\nline_primary\n")
			soloGit(t, repo, "add", "shared.txt")
			soloGit(t, repo, "commit", "-m", "concurrent primary change")
			primaryHead = soloGit(t, repo, "rev-parse", "HEAD")
			return soloSuccess("committed line2")
		case 3:
			if !strings.Contains(in.UserPrompt, "Rebase onto primary HEAD "+primaryHead) {
				t.Fatalf("stale-base retry omitted the latest primary HEAD: %s", in.UserPrompt)
			}
			cmd := exec.Command("git", "rebase", "--onto", primaryHead, base)
			cmd.Dir = wt
			if out, err := cmd.CombinedOutput(); err == nil || !runner.IsRebaseInProgress(wt) {
				t.Fatalf("expected the integrator's rebase to hit a conflict, got %v\n%s", err, out)
			}
			writeSoloFile(t, wt, "shared.txt", "line1\nline_primary\nline_typo\n")
			soloGit(t, wt, "add", "shared.txt")
			soloGit(t, wt, "-c", "core.editor=true", "rebase", "--continue")
			return soloSuccess("resolved conflict with an incorrect feature line")
		case 4:
			if !strings.Contains(in.UserPrompt, "integration verification failed for node n1") || !strings.Contains(in.UserPrompt, "feature line missing") {
				t.Fatalf("failed post-rebase receipt was not sent to the retry: %s", in.UserPrompt)
			}
			if head := soloGit(t, repo, "rev-parse", "HEAD"); head != primaryHead {
				t.Fatalf("failed verification advanced primary to %s", head)
			}
			writeSoloFile(t, wt, "shared.txt", "line1\nline_primary\nline2\n")
			soloGit(t, wt, "add", "shared.txt")
			soloGit(t, wt, "commit", "--amend", "--no-edit")
			return soloSuccess("fixed feature line while keeping both changes")
		default:
			t.Fatalf("unexpected turn %d: %s", calls, in.UserPrompt)
			return runner.RunTurnResult{}, nil
		}
	}}

	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:  repo,
		WorkItemID:     "wi-conflict-auto",
		UseWorktree:    true,
		MaxIterations:  2,
		RunnerOverride: mockRunner,
	})
	if err != nil {
		t.Fatalf("Solo Run: %v", err)
	}
	if res.Turns != 4 || res.Run.Status != "done" || res.WorkItem.Status != workflow.WorkDone || !res.Run.Worktree.Integrated || res.Run.Worktree.Path != "" {
		t.Fatalf("expected a verified rebase and cleanup after four turns, got %+v", res)
	}
	if content, err := os.ReadFile(filepath.Join(repo, "shared.txt")); err != nil || string(content) != "line1\nline_primary\nline2\n" {
		t.Fatalf("expected both sides after rebase, got %q (%v)", content, err)
	}
	if merges := soloGit(t, repo, "rev-list", "--merges", base+"..HEAD"); merges != "" {
		t.Fatalf("expected linear task history, got merge commits %q", merges)
	}
	snap, err := InspectRun(ctx, wf, repo, res.Run.ID, "")
	if err != nil || len(snap.Turns) != 4 {
		t.Fatalf("read turns: %+v (%v)", snap, err)
	}
	for _, check := range []struct{ turn, exitCode int }{{0, 0}, {2, 1}, {3, 0}} {
		turn := snap.Turns[check.turn]
		if len(turn.ReceiptIDs) != 1 {
			t.Fatalf("expected a real receipt for turn %d, got %+v", check.turn+1, turn)
		}
		rec, err := wf.GetReceipt(ctx, repo, turn.ReceiptIDs[0])
		if err != nil || rec == nil || rec.NodeID != "n1" || rec.ExitCode != check.exitCode || rec.Cwd == repo {
			t.Fatalf("unexpected verification receipt on turn %d: %+v (%v)", check.turn+1, rec, err)
		}
	}
}
