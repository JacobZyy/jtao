package scheduler

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

func TestSoloProjectStopHookContext(t *testing.T) {
	t.Setenv("JTAO_TEST_SOLO_PARENT_ENV", "preserved")
	for _, tt := range []struct {
		name      string
		kind      workflow.NodeKind
		isolation workflow.IsolationMode
		hasHook   bool
		wantEnv   []string
		wantHint  bool
	}{
		{
			name:     "Task with Stop Hook",
			hasHook:  true,
			wantEnv:  []string{"JTAO_SOLO_NODE_KIND=task", "JTAO_SOLO_TASK_NODE=1", "JTAO_PROJECT_STOP_HOOK=1"},
			wantHint: true,
		},
		{
			name:    "Task without Stop Hook",
			wantEnv: []string{"JTAO_SOLO_NODE_KIND=task", "JTAO_SOLO_TASK_NODE=1"},
		},
		{
			name:    "Verify with Stop Hook",
			kind:    workflow.NodeKindVerify,
			hasHook: true,
			wantEnv: []string{"JTAO_SOLO_NODE_KIND=verify", "JTAO_PROJECT_STOP_HOOK=1"},
		},
		{
			name:      "Read-only with Stop Hook",
			isolation: workflow.IsolationReadOnly,
			hasHook:   true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			ws := t.TempDir()
			wf := workflow.NewService()
			defer wf.Close()

			if tt.hasHook {
				if err := os.Mkdir(filepath.Join(ws, ".codex"), 0o755); err != nil {
					t.Fatal(err)
				}
				writeSoloFile(t, ws, ".codex/hooks.json", `{"hooks":{"Stop":[{"hooks":[
					{"type":"command","command":"check-diff","statusMessage":"Checking changed packages"}
				]}]}}`)
			}

			item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
				WorkspaceRoot: ws,
				Title:         "Test project Stop Hook context",
				IsolationMode: tt.isolation,
				Nodes:         []workflow.TaskNode{{ID: "n1", NodeKind: tt.kind, CanEditFiles: true}},
			})
			if err != nil {
				t.Fatal(err)
			}
			svc := &SoloService{Workflow: wf}
			res, err := svc.Run(ctx, SoloRunInput{
				WorkspaceRoot: ws,
				WorkItemID:    item.ID,
				RunnerOverride: stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
					wantEnv := tt.wantEnv
					if len(tt.wantEnv) > 0 {
						wantEnv = append(os.Environ(), tt.wantEnv...)
					}
					if !slices.Equal(in.Env, wantEnv) {
						t.Errorf("unexpected runner environment for Solo flags %v", tt.wantEnv)
					}
					for _, phrase := range []string{"native Stop Hook", "Checking changed packages", "incremental validation", "end of the turn", "targeted unit tests", "full suite"} {
						if strings.Contains(in.UserPrompt, phrase) != tt.wantHint {
							t.Errorf("prompt should contain %q = %v, got:\n%s", phrase, tt.wantHint, in.UserPrompt)
						}
					}
					return soloSuccess("completed")
				}},
			})
			if err != nil || res.Turns != 1 || res.Run.Status != "done" {
				t.Fatalf("expected one completed Solo turn, got %+v, %v", res, err)
			}
		})
	}
}

func TestSoloProjectStopHookContextUsesIsolatedCheckout(t *testing.T) {
	ctx := t.Context()
	repo := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()

	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		Title:         "Read project hooks in the isolated checkout",
		Nodes: []workflow.TaskNode{
			{ID: "configure-hook", CanEditFiles: true},
			{ID: "use-hook", CanEditFiles: true},
		},
		Edges: []workflow.TaskEdge{{FromNodeID: "configure-hook", ToNodeID: "use-hook"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot: repo,
		WorkItemID:    item.ID,
		RunnerOverride: stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			switch {
			case strings.Contains(in.UserPrompt, "Node `configure-hook`"):
				if in.ExecutionCwd == repo || slices.Contains(in.Env, "JTAO_PROJECT_STOP_HOOK=1") {
					t.Fatal("expected an isolated checkout without a Stop Hook")
				}
				writeSoloFile(t, in.ExecutionCwd, ".codex/hooks.json", `{"hooks":{"Stop":[{"hooks":[
					{"type":"command","command":"check-worktree","statusMessage":"Checking worktree changes"}
				]}]}}`)
				return soloSuccess("configured worktree hook", "file:.codex/hooks.json")
			case strings.Contains(in.UserPrompt, "Node `use-hook`"):
				if !slices.Contains(in.Env, "JTAO_PROJECT_STOP_HOOK=1") || !strings.Contains(in.UserPrompt, "Checking worktree changes") {
					t.Fatal("expected the Stop Hook added in the isolated checkout to be detected")
				}
				return soloSuccess("detected the new hook")
			case strings.Contains(in.UserPrompt, "Node `integrate`"):
				if len(in.Env) != 0 || strings.Contains(in.UserPrompt, "native Stop Hook") {
					t.Fatal("integration turn received business node Stop Hook context")
				}
				return runner.RunTurnResult{ParsedJSON: map[string]any{"outcome": "human-gate", "summary": "integration context checked"}}, nil
			default:
				t.Fatalf("unexpected Solo prompt:\n%s", in.UserPrompt)
				return runner.RunTurnResult{}, nil
			}
		}},
	})
	if err != nil || res.Turns != 3 || res.Run.Status != "human-gate" {
		t.Fatalf("expected two business turns followed by an integration turn, got %+v, %v", res, err)
	}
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
		WorkspaceRoot:  ws,
		WorkItemID:     "wi-perm-block",
		Provider:       "codex",
		IsolationMode:  workflow.IsolationDirect,
		RunnerOverride: mockRunner,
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
		WorkspaceRoot:  wsDown,
		WorkItemID:     "wi-frontend",
		Provider:       "codex",
		IsolationMode:  workflow.IsolationDirect,
		RunnerOverride: mockRunner,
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
		IsolationMode:  workflow.IsolationWorktree,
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

func TestSoloVerifyNodeHostPrecheckPassesZeroToken(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()

	writeSoloFile(t, ws, "ready.txt", "ok\n")
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-verify-zero-token",
		Title:         "Host pre-verification passes in zero model turns",
		Objective:     "Verify ready.txt without invoking a model",
		Route:         "verify",
		SetActive:     true,
		Nodes: []workflow.TaskNode{{
			ID:       "v1",
			Title:    "Verify file",
			Role:     "verifier",
			NodeKind: workflow.NodeKindVerify,
			VerifySpec: &workflow.VerifyCommandSpec{
				Command: "sh",
				Args:    []string{"-c", `grep -qx "$JTAO_SOLO_EXPECTED" ready.txt`},
				Env:     map[string]string{"JTAO_SOLO_EXPECTED": "ok"},
			},
		}},
	}); err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}

	calls := 0
	mockRunner := stubAgentRunner{fn: func(_ context.Context, _ runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		return soloSuccess("should not be called")
	}}

	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:  ws,
		WorkItemID:     "wi-verify-zero-token",
		IsolationMode:  workflow.IsolationDirect,
		MaxIterations:  2,
		RunnerOverride: mockRunner,
	})
	if err != nil {
		t.Fatalf("Solo Run: %v", err)
	}
	if calls != 0 || res.Turns != 0 {
		t.Fatalf("expected 0 model calls and 0 turns when host pre-verification passes, got calls=%d turns=%d", calls, res.Turns)
	}
	if res.Run.Status != "done" || res.WorkItem.Status != workflow.WorkDone {
		t.Fatalf("expected work item done after 0-token host pre-verification, got run=%s wi=%s note=%s", res.Run.Status, res.WorkItem.Status, res.FinalNote)
	}
	detail, err := wf.GetWorkItem(ctx, ws, "wi-verify-zero-token")
	if err != nil || detail == nil || len(detail.Nodes) != 1 || detail.Nodes[0].Status != workflow.NodeDone || len(detail.Nodes[0].EvidenceRefs) != 1 {
		t.Fatalf("expected v1 done with one receipt evidence ref, got %+v (%v)", detail, err)
	}
}

func TestSoloVerifyNodeHostPrecheckFailureFeedsRealOutputToAgent(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()

	writeSoloFile(t, ws, "ready.txt", "broken\n")
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-verify-fix-after-precheck",
		Title:         "Host pre-verification failure feeds output to agent",
		Objective:     "Fix ready.txt when host pre-verification fails",
		Route:         "verify",
		SetActive:     true,
		Nodes: []workflow.TaskNode{{
			ID:       "v1",
			Title:    "Verify file",
			Role:     "verifier",
			NodeKind: workflow.NodeKindVerify,
			VerifySpec: &workflow.VerifyCommandSpec{
				Command: "sh",
				Args:    []string{"-c", "grep -qx fixed ready.txt || { echo 'expected fixed in ready.txt' >&2; exit 1; }"},
			},
		}},
	}); err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}

	calls := 0
	mockRunner := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		if !strings.Contains(in.UserPrompt, "Host pre-verification failed") || !strings.Contains(in.UserPrompt, "expected fixed in ready.txt") {
			t.Fatalf("expected host pre-verification failure output in prompt, got:\n%s", in.UserPrompt)
		}
		writeSoloFile(t, ws, "ready.txt", "fixed\n")
		return soloSuccess("fixed ready.txt", "file:ready.txt")
	}}

	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:  ws,
		WorkItemID:     "wi-verify-fix-after-precheck",
		IsolationMode:  workflow.IsolationDirect,
		MaxIterations:  3,
		RunnerOverride: mockRunner,
	})
	if err != nil {
		t.Fatalf("Solo Run: %v", err)
	}
	if calls != 1 || res.Turns != 1 {
		t.Fatalf("expected 1 repair turn after host precheck failure, got calls=%d turns=%d", calls, res.Turns)
	}
	if res.Run.Status != "done" || res.WorkItem.Status != workflow.WorkDone {
		t.Fatalf("expected done after repair and host re-verification, got run=%s wi=%s note=%s", res.Run.Status, res.WorkItem.Status, res.FinalNote)
	}
}

func TestSoloResumeAllowsProviderOverride(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-resume-provider",
		Title:         "Resume respects provider override",
		Objective:     "Switch provider on resume",
		Route:         "implement",
		SetActive:     true,
		Nodes: []workflow.TaskNode{{
			ID:    "n1",
			Title: "Task node",
			Role:  "implementer",
		}},
	}); err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}

	svc := &SoloService{Workflow: wf}
	first, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot: ws,
		WorkItemID:    "wi-resume-provider",
		Provider:      "codex",
		IsolationMode: workflow.IsolationDirect,
		MaxIterations: 1,
		RunnerOverride: stubAgentRunner{fn: func(_ context.Context, _ runner.RunTurnInput) (runner.RunTurnResult, error) {
			return runner.RunTurnResult{
				ParsedJSON: map[string]any{
					"outcome": "blocked", "summary": "paused", "nextAction": "",
					"evidenceRefs": []any{}, "filesTouched": []any{},
					"selfReport": map[string]any{"progressMade": false, "blockedReason": "wait", "blockerKind": "environment", "summary": "paused"},
				},
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("initial Solo Run: %v", err)
	}

	resumed, err := svc.ResumeWithOptions(ctx, SoloResumeInput{
		WorkspaceRoot: ws,
		RunID:         first.Run.ID,
		Provider:      "claude",
		MaxIterations: 2,
		RunnerOverride: stubAgentRunner{fn: func(_ context.Context, _ runner.RunTurnInput) (runner.RunTurnResult, error) {
			return soloSuccess("completed after resume")
		}},
	})
	if err != nil {
		t.Fatalf("ResumeWithOptions: %v", err)
	}
	if resumed.Run.Provider != "claude" || resumed.Run.Status != "done" {
		t.Fatalf("expected resumed run provider=claude and status=done, got provider=%s status=%s", resumed.Run.Provider, resumed.Run.Status)
	}
}

func TestSoloTransientNetworkDisconnectBacksOffWithoutConsumingNodeRetries(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-infra-backoff-recover",
		Title:         "Transient 502 backoff recovery",
		Objective:     "Survive transient upstream disconnects without burning node retry budget",
		Route:         "implement",
		SetActive:     true,
		Nodes: []workflow.TaskNode{{
			ID:         "n1",
			Title:      "Implement feature",
			Role:       "implementer",
			MaxRetries: 2,
		}},
	}); err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}

	var sleeps []time.Duration
	attempt := 0
	mockRunner := stubAgentRunner{fn: func(_ context.Context, _ runner.RunTurnInput) (runner.RunTurnResult, error) {
		attempt++
		switch attempt {
		case 1:
			return runner.RunTurnResult{
				ExitCode:     1,
				RawOutput:    "[offloaded to artifact:1 (700000 bytes)]\n...(truncated)",
				ErrorExcerpt: "ERROR: stream disconnected before completion: OpenAI can't be reached (502: you can retry your request)",
			}, nil
		case 2:
			return runner.RunTurnResult{
				ExitCode:  1,
				RawOutput: "ERROR: Reconnecting... 5/5\nERROR: workspace routing discovery failed\n",
			}, nil
		case 3:
			return runner.RunTurnResult{
				ExitCode:  1,
				RawOutput: "ERROR: 429 Too Many Requests: rate limit exceeded\n",
			}, nil
		default:
			return soloSuccess("implemented cleanly after network recovered")
		}
	}}

	svc := &SoloService{
		Workflow: wf,
		SleepFunc: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	}

	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:  ws,
		WorkItemID:     "wi-infra-backoff-recover",
		IsolationMode:  workflow.IsolationDirect,
		MaxIterations:  10,
		RunnerOverride: mockRunner,
	})
	if err != nil {
		t.Fatalf("Solo Run: %v", err)
	}
	if res.Run.Status != "done" || res.WorkItem.Status != workflow.WorkDone {
		t.Fatalf("expected recovery to done, got run=%s wi=%s note=%s", res.Run.Status, res.WorkItem.Status, res.FinalNote)
	}
	if res.Run.Backoff.ConsecutiveFailures != 0 {
		t.Fatalf("expected consecutive infra failures reset after success, got %d", res.Run.Backoff.ConsecutiveFailures)
	}
	wantSleeps := []time.Duration{15 * time.Second, 30 * time.Second, 60 * time.Second}
	if len(sleeps) != len(wantSleeps) {
		t.Fatalf("expected backoff sleeps %v, got %v", wantSleeps, sleeps)
	}
	for i, want := range wantSleeps {
		if sleeps[i] != want {
			t.Fatalf("sleep[%d]: want %v, got %v", i, want, sleeps[i])
		}
	}

	detail, err := wf.GetWorkItem(ctx, ws, "wi-infra-backoff-recover")
	if err != nil || detail == nil || len(detail.Nodes) != 1 {
		t.Fatalf("GetWorkItem: %+v (%v)", detail, err)
	}
	if detail.Nodes[0].RetryCount != 0 {
		t.Fatalf("transient infra retries must not consume business node retryCount, got %d", detail.Nodes[0].RetryCount)
	}

	db, err := wf.DB(ctx, ws)
	if err != nil {
		t.Fatalf("wf.DB: %v", err)
	}
	turns, err := loadRunTurns(ctx, db, res.Run.ID)
	if err != nil {
		t.Fatalf("loadRunTurns: %v", err)
	}
	if len(turns) != 4 {
		t.Fatalf("expected 4 turns recorded, got %d", len(turns))
	}
	if turns[0].FailureClass != "provider-overloaded" || turns[0].Handoff == nil || !strings.Contains(turns[0].Handoff.Summary, "stream disconnected before completion") {
		t.Fatalf("expected turn 1 to preserve provider-overloaded + real ErrorExcerpt, got %+v", turns[0])
	}
	if turns[1].FailureClass != "provider-overloaded" || turns[2].FailureClass != "rate-limited" {
		t.Fatalf("unexpected failure classes: turn2=%s turn3=%s", turns[1].FailureClass, turns[2].FailureClass)
	}
}

func TestSoloConsecutiveInfraFailuresAbortCleanlyAndPreserveExactError(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-infra-abort",
		Title:         "Persistent upstream outage",
		Objective:     "Abort cleanly after maxConsecutiveInfraErrors",
		Route:         "implement",
		SetActive:     true,
		Nodes: []workflow.TaskNode{{
			ID:         "n1",
			Title:      "Implement feature",
			Role:       "implementer",
			MaxRetries: 2,
		}},
	}); err != nil {
		t.Fatalf("CreateWorkItem: %v", err)
	}

	var sleeps []time.Duration
	mockRunner := stubAgentRunner{fn: func(_ context.Context, _ runner.RunTurnInput) (runner.RunTurnResult, error) {
		return runner.RunTurnResult{
			ExitCode:     1,
			ErrorExcerpt: "ERROR: stream disconnected before completion: 502 Bad Gateway",
		}, nil
	}}

	svc := &SoloService{
		Workflow: wf,
		SleepFunc: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	}

	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:  ws,
		WorkItemID:     "wi-infra-abort",
		IsolationMode:  workflow.IsolationDirect,
		MaxIterations:  10,
		RunnerOverride: mockRunner,
	})
	if err != nil {
		t.Fatalf("Solo Run: %v", err)
	}
	if res.Run.Status != "failed" || res.WorkItem.Status != workflow.WorkBlocked {
		t.Fatalf("expected failed run and blocked work item, got run=%s wi=%s", res.Run.Status, res.WorkItem.Status)
	}
	if res.Turns != maxConsecutiveInfraErrors {
		t.Fatalf("expected %d turns before abort, got %d", maxConsecutiveInfraErrors, res.Turns)
	}
	if len(sleeps) != maxConsecutiveInfraErrors-1 {
		t.Fatalf("expected %d backoff sleeps before abort, got %v", maxConsecutiveInfraErrors-1, sleeps)
	}
	if !strings.Contains(res.FinalNote, "stream disconnected before completion") {
		t.Fatalf("expected FinalNote to preserve exact infra error, got %q", res.FinalNote)
	}
}
