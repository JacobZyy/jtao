package scheduler

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

type worktreeEditingRunner struct {
	calls int
	file  string
	body  string
}

func (r *worktreeEditingRunner) ID() string { return "codex" }

func (r *worktreeEditingRunner) CheckReadiness() runner.ReadinessCheck {
	return runner.ReadinessCheck{OK: true, Provider: "codex"}
}

func (r *worktreeEditingRunner) RunTurn(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
	r.calls++
	target := filepath.Join(in.ExecutionCwd, r.file)
	if err := os.WriteFile(target, []byte(r.body), 0o644); err != nil {
		return runner.RunTurnResult{ExitCode: 1, Error: err.Error()}, nil
	}
	return runner.RunTurnResult{
		ExitCode: 0,
		ParsedJSON: map[string]any{
			"outcome":      "success",
			"summary":      "wrote " + r.file,
			"nextAction":   "done",
			"evidenceRefs": []any{"file:" + r.file},
			"filesTouched": []any{r.file},
			"selfReport": map[string]any{
				"progressMade":  true,
				"blockedReason": "",
				"summary":       "wrote " + r.file,
			},
		},
	}, nil
}

func initSoloGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	run("init", "-b", "main")
	run("config", "user.name", "Test User")
	run("config", "user.email", "test@example.com")

	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".jtao/\n.setup-ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	envToml := filepath.Join(dir, ".codex", "environments", "environment.toml")
	if err := os.MkdirAll(filepath.Dir(envToml), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envToml, []byte("version = 1\n[setup]\nscript = '''\necho ready > .setup-ok\n'''\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "chore: initial commit")
	return dir
}

func TestSoloAutoWorktreeSetupAndRebaseIntegration(t *testing.T) {
	ctx := context.Background()
	repo := initSoloGitRepo(t)

	wf := workflow.NewService()
	defer wf.Close()

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		ID:            "wi-wt-auto",
		Title:         "Auto worktree integration",
		Objective:     "Verify setup and auto rebase integration",
		Nodes: []workflow.TaskNode{
			{
				ID:        "n1",
				Title:     "Edit delivered file and verify setup ran",
				Role:      "implementer",
				Objective: "Write delivered.txt",
				VerifySpec: &workflow.VerifyCommandSpec{
					Command:          "sh",
					Args:             []string{"-c", "test -f .setup-ok && test -f delivered.txt"},
					ExpectedExitCode: 0,
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	fake := &worktreeEditingRunner{file: "delivered.txt", body: "integrated!\n"}
	svc := &SoloService{Workflow: wf}

	// Note: UseWorktree is false and DisableWorktree is false -> auto-enabled because repo is a git repo.
	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:  repo,
		WorkItemID:     "wi-wt-auto",
		RunnerOverride: fake,
	})
	if err != nil {
		t.Fatalf("SoloService.Run: %v", err)
	}
	if res.Run.Status != "done" || res.WorkItem.Status != workflow.WorkDone {
		t.Fatalf("expected done run and workItem, got run=%s wi=%s note=%s", res.Run.Status, res.WorkItem.Status, res.FinalNote)
	}
	if res.Run.Worktree == nil || !res.Run.Worktree.Integrated || res.Run.Worktree.IntegratedCommit == "" {
		t.Fatalf("expected integrated worktree metadata, got %+v", res.Run.Worktree)
	}
	if res.Run.Worktree.IntegratedMessage == "" || res.Run.Worktree.IntegratedBranch != "main" {
		t.Fatalf("expected integrated commit message and branch recorded, got %+v", res.Run.Worktree)
	}
	if res.Run.Worktree.Path != "" {
		t.Fatalf("expected temporary worktree cleaned up after integration, got %q", res.Run.Worktree.Path)
	}

	// Delivered file must now exist cleanly committed in primary worktree.
	gotBytes, err := os.ReadFile(filepath.Join(repo, "delivered.txt"))
	if err != nil || string(gotBytes) != "integrated!\n" {
		t.Fatalf("expected delivered.txt integrated in primary worktree, got %q err=%v", string(gotBytes), err)
	}
}

func TestSoloWorktreeDirtyPrimaryBlocksThenResumeIntegratesWithoutModelCall(t *testing.T) {
	ctx := context.Background()
	repo := initSoloGitRepo(t)

	wf := workflow.NewService()
	defer wf.Close()

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		ID:            "wi-wt-resume",
		Title:         "Dirty primary recovery",
		Objective:     "Pause integration when primary is dirty, then resume cleanly",
		Nodes: []workflow.TaskNode{
			{
				ID:        "n1",
				Title:     "Write output.txt",
				Role:      "implementer",
				Objective: "Write output.txt",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Dirty primary worktree before running.
	dirtyFile := filepath.Join(repo, "wip-local.txt")
	if err := os.WriteFile(dirtyFile, []byte("user wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fake := &worktreeEditingRunner{file: "output.txt", body: "done\n"}
	svc := &SoloService{Workflow: wf}

	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:  repo,
		WorkItemID:     "wi-wt-resume",
		RunnerOverride: fake,
	})
	if err != nil {
		t.Fatalf("SoloService.Run: %v", err)
	}
	if res.Run.Status != "blocked" || res.WorkItem.Status != workflow.WorkBlocked {
		t.Fatalf("expected blocked status when primary is dirty, got run=%s wi=%s", res.Run.Status, res.WorkItem.Status)
	}
	if res.Run.Worktree == nil || !res.Run.Worktree.Preserved || res.Run.Worktree.Path == "" {
		t.Fatalf("expected worktree preserved for resume, got %+v", res.Run.Worktree)
	}
	if fake.calls != 1 {
		t.Fatalf("expected 1 agent call, got %d", fake.calls)
	}

	// Clean primary worktree, then resume -> integrates with ZERO additional agent calls!
	if err := os.Remove(dirtyFile); err != nil {
		t.Fatal(err)
	}
	resumed, err := svc.Resume(ctx, repo, res.Run.ID, 20, 0, PacingConfig{}, fake)
	if err != nil {
		t.Fatalf("SoloService.Resume: %v", err)
	}
	if resumed.Run.Status != "done" || resumed.WorkItem.Status != workflow.WorkDone {
		t.Fatalf("expected done after resume integration, got run=%s wi=%s note=%s", resumed.Run.Status, resumed.WorkItem.Status, resumed.FinalNote)
	}
	if fake.calls != 1 {
		t.Fatalf("expected zero additional model calls on integration resume, got %d total calls", fake.calls)
	}
	if _, err := os.Stat(filepath.Join(repo, "output.txt")); err != nil {
		t.Fatalf("expected output.txt integrated into primary after resume: %v", err)
	}
}
