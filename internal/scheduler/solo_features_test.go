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

func TestSoloAutoResolvesRebaseConflictAndVerifiesBeforeIntegrating(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	repo := t.TempDir()
	runGitCmd := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGitCmd(repo, "init", "-b", "main")
	runGitCmd(repo, "config", "user.name", "tester")
	runGitCmd(repo, "config", "user.email", "tester@example.com")
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("line1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "add", ".")
	runGitCmd(repo, "commit", "-m", "init")

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		ID:            "wi-conflict-auto",
		Title:         "Auto Resolve Rebase Conflict",
		Objective:     "Append line2 and survive concurrent primary edit",
		Nodes: []workflow.TaskNode{
			{
				ID:         "n1",
				Title:      "Update shared.txt",
				Role:       "implementer",
				VerifySpec: &workflow.VerifyCommandSpec{Command: "sh", Args: []string{"-c", "grep -q line2 shared.txt && grep -q line1 shared.txt"}, ExpectedExitCode: 0},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	turnCount := 0
	mockRunner := stubAgentRunner{
		fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			turnCount++
			if turnCount == 1 {
				// Edit shared.txt in isolated worktree.
				if err := os.WriteFile(filepath.Join(in.ExecutionCwd, "shared.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
					return runner.RunTurnResult{}, err
				}
				// Simultaneously advance primary worktree on the exact same line to force a rebase conflict!
				if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("line1\nline_primary\n"), 0o644); err != nil {
					return runner.RunTurnResult{}, err
				}
				runGitCmd(repo, "add", "shared.txt")
				runGitCmd(repo, "commit", "-m", "concurrent primary change")
				return runner.RunTurnResult{
					ExitCode: 0,
					ParsedJSON: map[string]any{
						"outcome":      "success",
						"summary":      "added line2",
						"nextAction":   "",
						"evidenceRefs": []any{"file:shared.txt"},
						"filesTouched": []any{"shared.txt"},
						"selfReport": map[string]any{
							"progressMade":  true,
							"blockedReason": "",
							"blockerKind":   "none",
							"summary":       "added line2",
						},
					},
				}, nil
			}

			// Turn 2: Conflict resolution turn inside isolated worktree!
			if !strings.Contains(in.UserPrompt, "Rebase Conflict Resolution") {
				t.Fatalf("expected conflict resolution prompt on turn 2, got: %s", in.UserPrompt)
			}
			if !runner.IsRebaseInProgress(in.ExecutionCwd) {
				t.Fatalf("expected git rebase to be in progress during conflict resolution turn")
			}
			// Preserve BOTH primary and worktree lines, then git add & git rebase --continue!
			if err := os.WriteFile(filepath.Join(in.ExecutionCwd, "shared.txt"), []byte("line1\nline_primary\nline2\n"), 0o644); err != nil {
				return runner.RunTurnResult{}, err
			}
			runGitCmd(in.ExecutionCwd, "add", "shared.txt")
			cmd := exec.Command("git", "rebase", "--continue")
			cmd.Dir = in.ExecutionCwd
			cmd.Env = append(os.Environ(), "GIT_EDITOR=true")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git rebase --continue: %v\n%s", err, string(out))
			}
			return runner.RunTurnResult{
				ExitCode: 0,
				ParsedJSON: map[string]any{
					"outcome":      "success",
					"summary":      "resolved conflict keeping both lines",
					"nextAction":   "",
					"evidenceRefs": []any{"file:shared.txt"},
					"filesTouched": []any{"shared.txt"},
					"selfReport": map[string]any{
						"progressMade":  true,
						"blockedReason": "",
						"blockerKind":   "none",
						"summary":       "conflict resolved",
					},
				},
			}, nil
		},
	}

	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:  repo,
		WorkItemID:     "wi-conflict-auto",
		Provider:       "codex",
		UseWorktree:    true,
		RunnerOverride: mockRunner,
	})
	if err != nil {
		t.Fatalf("Solo Run error: %v", err)
	}
	if turnCount != 2 {
		t.Fatalf("expected 2 turns (1 impl + 1 conflict resolve), got %d", turnCount)
	}
	if res.Run.Status != "done" || res.WorkItem.Status != workflow.WorkDone {
		t.Fatalf("expected auto-resolved run to complete cleanly, got run=%q wi=%q note=%q", res.Run.Status, res.WorkItem.Status, res.FinalNote)
	}
	if res.Run.Worktree == nil || !res.Run.Worktree.Integrated {
		t.Fatalf("expected integrated=true after auto conflict resolution, got %+v", res.Run.Worktree)
	}
	finalContent, err := os.ReadFile(filepath.Join(repo, "shared.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(finalContent) != "line1\nline_primary\nline2\n" {
		t.Fatalf("expected merged content preserving both sides, got %q", string(finalContent))
	}
	// Verify linear history (no merge commits).
	merges := runGitCmd(repo, "rev-list", "--merges", "HEAD")
	if merges != "" {
		t.Fatalf("expected strictly linear history with zero merge commits, got %q", merges)
	}
}
