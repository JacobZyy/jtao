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

func soloGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_EDITOR=true")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeSoloFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func soloSuccess(summary string, refs ...string) (runner.RunTurnResult, error) {
	return runner.RunTurnResult{
		ParsedJSON: map[string]any{
			"outcome":      "success",
			"summary":      summary,
			"evidenceRefs": refs,
			"selfReport": map[string]any{
				"progressMade": true,
			},
		},
	}, nil
}

func initSoloGitRepo(t *testing.T) string {
	t.Helper()
	t.Setenv("JTAO_WORKTREE_ROOT", t.TempDir())
	dir := t.TempDir()
	soloGit(t, dir, "init", "-b", "main")
	soloGit(t, dir, "config", "user.name", "Test User")
	soloGit(t, dir, "config", "user.email", "test@example.com")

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
	soloGit(t, dir, "add", ".")
	soloGit(t, dir, "commit", "-m", "chore: initial commit")
	return dir
}

func TestSoloAutoWorktreeIntegrationCommitsWithNativeHook(t *testing.T) {
	ctx := context.Background()
	repo := initSoloGitRepo(t)
	initialHead := soloGit(t, repo, "rev-parse", "HEAD")
	hook := filepath.Join(repo, ".git", "hooks", "commit-msg")
	soloGit(t, repo, "config", "core.hooksPath", filepath.Dir(hook))
	if err := os.WriteFile(hook, []byte(`#!/bin/sh
if [ "$(cat "$1")" = "feat: deliver file" ]; then
  exit 0
fi
echo "commit subject must be feat: deliver file" >&2
exit 1
`), 0o755); err != nil {
		t.Fatal(err)
	}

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

	calls := 0
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		wt := in.ExecutionCwd
		if wt == repo {
			t.Fatal("turn ran in the primary worktree")
		}
		if calls == 1 {
			if !strings.Contains(in.UserPrompt, "Leave your changes uncommitted") || !strings.Contains(in.UserPrompt, "Do not run git commit or integrate into the primary worktree") {
				t.Fatalf("missing business node Git instructions: %s", in.UserPrompt)
			}
			writeSoloFile(t, wt, "delivered.txt", "integrated!\n")
			return soloSuccess("wrote delivered.txt", "file:delivered.txt")
		}
		for _, part := range []string{"Node `integrate`", "excluding .jtao/", "native git commit", "Never use --no-verify", "without pre-reading", "actual error", "without creating an empty commit", "Never run git push or git merge"} {
			if !strings.Contains(in.UserPrompt, part) {
				t.Fatalf("integration prompt is missing %q: %s", part, in.UserPrompt)
			}
		}
		if got := soloGit(t, wt, "rev-parse", "HEAD"); got != initialHead {
			t.Fatalf("work was committed before the integration turn: %s", got)
		}
		if err := os.MkdirAll(filepath.Join(wt, ".jtao"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeSoloFile(t, wt, ".jtao/runtime.txt", "local runtime data")
		soloGit(t, wt, "add", "-f", ".jtao/runtime.txt")
		soloGit(t, wt, "restore", "--staged", "--", ".jtao/")
		soloGit(t, wt, "add", "--", "delivered.txt")
		cmd := exec.Command("git", "commit", "-m", "deliver file")
		cmd.Dir = wt
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "commit subject must be feat: deliver file") {
			t.Fatalf("native commit must report the hook error: %v\n%s", err, out)
		}
		soloGit(t, wt, "commit", "-m", "feat: deliver file")
		return soloSuccess("committed after fixing the hook error")
	}}
	svc := &SoloService{Workflow: wf}

	// Note: UseWorktree is false and DisableWorktree is false -> auto-enabled because repo is a git repo.
	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:  repo,
		WorkItemID:     "wi-wt-auto",
		MaxIterations:  1,
		RunnerOverride: fake,
	})
	if err != nil {
		t.Fatalf("SoloService.Run: %v", err)
	}
	if res.Run.Status != "done" || res.WorkItem.Status != workflow.WorkDone {
		t.Fatalf("expected done run and workItem, got run=%s wi=%s note=%s", res.Run.Status, res.WorkItem.Status, res.FinalNote)
	}
	if res.Run.MaxIterations != 3 || res.Turns != 2 || calls != 2 {
		t.Fatalf("expected +2 iterations and two model turns, got max=%d turns=%d calls=%d", res.Run.MaxIterations, res.Turns, calls)
	}
	if res.Run.Worktree == nil || !res.Run.Worktree.Integrated || res.Run.Worktree.IntegratedCommit == "" {
		t.Fatalf("expected integrated worktree metadata, got %+v", res.Run.Worktree)
	}
	if res.Run.Worktree.IntegratedMessage != "feat: deliver file" || res.Run.Worktree.IntegratedBranch != "main" {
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
	if changed := soloGit(t, repo, "diff", "--name-only", initialHead, "HEAD"); changed != "delivered.txt" {
		t.Fatalf("expected only the delivered file in the commit, got %q", changed)
	}
}

func TestSoloWorktreeMergePendingResumesWithoutModelCall(t *testing.T) {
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
			{
				ID:       "final",
				NodeKind: workflow.NodeKindMergeGate,
				VerifySpec: &workflow.VerifyCommandSpec{
					Command: "sh",
					Args:    []string{"-c", "test ! -f .jtao/verified && mkdir -p .jtao && touch .jtao/verified"},
				},
			},
		},
		Edges: []workflow.TaskEdge{{FromNodeID: "n1", ToNodeID: "final"}},
	}); err != nil {
		t.Fatal(err)
	}

	initialHead := soloGit(t, repo, "rev-parse", "HEAD")
	dirtyFile := filepath.Join(repo, "output.txt")
	writeSoloFile(t, repo, "output.txt", "user wip\n")
	writeSoloFile(t, repo, "unrelated.txt", "preserve this work\n")
	calls := 0
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		if calls == 1 {
			writeSoloFile(t, in.ExecutionCwd, "output.txt", "done\n")
			return soloSuccess("updated output", "file:output.txt")
		}
		if calls != 2 {
			t.Fatalf("resume unexpectedly called the model: %s", in.UserPrompt)
		}
		soloGit(t, in.ExecutionCwd, "add", "output.txt")
		soloGit(t, in.ExecutionCwd, "commit", "-m", "feat: update output")
		return soloSuccess("committed output")
	}}
	svc := &SoloService{Workflow: wf}

	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:  repo,
		WorkItemID:     "wi-wt-resume",
		MaxIterations:  1,
		Pacing:         PacingConfig{Enabled: true, QuotaMaxTurns: 2, QuotaWindow: time.Hour},
		RunnerOverride: fake,
	})
	if err != nil {
		t.Fatalf("SoloService.Run: %v", err)
	}
	if res.Run.Status != "merge_pending" || res.WorkItem.Status != workflow.WorkMergePending {
		t.Fatalf("expected merge_pending with an overlapping primary change, got run=%s wi=%s note=%s", res.Run.Status, res.WorkItem.Status, res.FinalNote)
	}
	if res.Run.Worktree == nil || !res.Run.Worktree.Preserved || res.Run.Worktree.Path == "" {
		t.Fatalf("expected worktree preserved for resume, got %+v", res.Run.Worktree)
	}
	if calls != 2 {
		t.Fatalf("expected business and integration turns, got %d", calls)
	}
	source := res.Run.Worktree.Path
	sourceHead := soloGit(t, source, "rev-parse", "HEAD")
	if head := soloGit(t, repo, "rev-parse", "HEAD"); head != initialHead || sourceHead == initialHead || res.Run.Worktree.IntegratedCommit != sourceHead {
		t.Fatalf("pending integration moved the primary or lost the commit: primary=%s source=%s worktree=%+v", head, sourceHead, res.Run.Worktree)
	}
	if got, err := os.ReadFile(dirtyFile); err != nil || string(got) != "user wip\n" {
		t.Fatalf("pending integration overwrote local work: %q, %v", got, err)
	}
	snapshot, err := InspectRun(ctx, wf, repo, res.Run.ID, "")
	if err != nil || snapshot.Run.Status != "merge_pending" || snapshot.DoneGate.OK || len(snapshot.Turns) != 2 {
		t.Fatalf("expected persisted merge_pending with an unfinished gate: %+v (%v)", snapshot, err)
	}
	if len(snapshot.Turns[1].ReceiptIDs) != 1 || len(snapshot.Run.Worktree.IntegrationReceiptIDs) != 1 {
		t.Fatalf("expected the gate receipt to persist with the pending commit: %+v", snapshot.Run.Worktree)
	}
	deps := EvaluateWorkItemDependencies(ctx, wf, repo, []workflow.WorkItemDependency{{WorkItemID: "wi-wt-resume"}})
	if deps.AllSatisfied || deps.Failed || len(deps.Items) != 1 || deps.Items[0].Status != "merge_pending" {
		t.Fatalf("downstream should wait for integration: %+v", deps)
	}

	// Clean primary worktree, then resume -> integrates with ZERO additional agent calls!
	if err := os.Remove(dirtyFile); err != nil {
		t.Fatal(err)
	}
	svc.SleepFunc = func(_ context.Context, d time.Duration) error {
		t.Fatalf("host-only integration should bypass model pacing, asked to wait %v", d)
		return nil
	}
	resumed, err := svc.Resume(ctx, repo, res.Run.ID, 0, 0, PacingConfig{Enabled: true, QuotaMaxTurns: 2, QuotaWindow: time.Hour}, fake)
	if err != nil {
		t.Fatalf("SoloService.Resume: %v", err)
	}
	if resumed.Run.Status != "done" || resumed.WorkItem.Status != workflow.WorkDone {
		t.Fatalf("expected done after resume integration, got run=%s wi=%s note=%s", resumed.Run.Status, resumed.WorkItem.Status, resumed.FinalNote)
	}
	if calls != 2 || resumed.Turns != 0 || resumed.Run.CurrentIteration != res.Run.CurrentIteration {
		t.Fatalf("expected zero model turns on resume, got %d calls and %+v", calls, resumed)
	}
	if head := soloGit(t, repo, "rev-parse", "HEAD"); head != sourceHead || resumed.Run.Worktree.Path != "" {
		t.Fatalf("expected exact verified commit and worktree cleanup, got HEAD=%s worktree=%+v", head, resumed.Run.Worktree)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatalf("preserved worktree should be removed after resume, stat=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(repo, "unrelated.txt")); err != nil || string(got) != "preserve this work\n" {
		t.Fatalf("resume modified unrelated local work: %q, %v", got, err)
	}
}

func TestSoloIntegrationJoinsBusinessLeavesAndSkipsCleanWorktree(t *testing.T) {
	ctx := t.Context()
	repo := initSoloGitRepo(t)
	base := soloGit(t, repo, "rev-parse", "HEAD")
	wf := workflow.NewService()
	defer wf.Close()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		Title:         "Verify existing files",
		Nodes:         []workflow.TaskNode{{ID: "a"}, {ID: "b"}, {ID: "c"}},
		Edges:         []workflow.TaskEdge{{FromNodeID: "a", ToNodeID: "b"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		if strings.Contains(in.UserPrompt, "Node `integrate`") {
			t.Fatal("clean worktree reached an agent for integration")
		}
		return soloSuccess("checked the existing files", "file:.gitignore")
	}}
	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot: repo, WorkItemID: item.ID, RunnerOverride: fake, MaxIterations: 3,
	})
	if err != nil || res.Run.Status != "done" || res.Run.MaxIterations != 5 || res.Turns != 3 || res.Run.Worktree.Path != "" {
		t.Fatalf("expected three business turns and a host-only skip, got %+v (%v)", res, err)
	}
	detail, err := wf.GetWorkItem(ctx, repo, item.ID)
	if err != nil || len(detail.Nodes) != 4 || len(detail.Edges) != 3 {
		t.Fatalf("expected a persisted integration join: %+v (%v)", detail, err)
	}
	gate := detail.Nodes[3]
	if gate.ID != "integrate" || gate.NodeKind != workflow.NodeKindMergeGate || gate.Role != workflow.IntegratorRole || gate.Status != workflow.NodeSkipped {
		t.Fatalf("unexpected integration node: %+v", gate)
	}
	expected := map[string]bool{"b": true, "c": true}
	for _, edge := range detail.Edges {
		if edge.ToNodeID == gate.ID {
			delete(expected, edge.FromNodeID)
		}
	}
	if len(expected) != 0 || soloGit(t, repo, "rev-parse", "HEAD") != base {
		t.Fatalf("wrong dependencies or unexpected commit: %+v", detail.Edges)
	}
}

func TestSoloResumeSendsStalePendingCommitBackToIntegrationAgent(t *testing.T) {
	ctx := t.Context()
	repo := initSoloGitRepo(t)
	base := soloGit(t, repo, "rev-parse", "HEAD")
	writeSoloFile(t, repo, "feature.txt", "operator edits")
	wf := workflow.NewService()
	defer wf.Close()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		Title:         "Rebase a stale pending commit",
		Nodes: []workflow.TaskNode{{
			ID: "business",
			VerifySpec: &workflow.VerifyCommandSpec{
				Command: "sh",
				Args:    []string{"-c", "test -f feature.txt"},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	var latestHead string
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		wt := in.ExecutionCwd
		if calls == 1 {
			writeSoloFile(t, wt, "feature.txt", "feature")
			soloGit(t, wt, "add", "feature.txt")
			soloGit(t, wt, "commit", "-m", "existing task commit")
			return soloSuccess("already committed", "file:feature.txt")
		}
		if calls != 2 || latestHead == "" || !strings.Contains(in.UserPrompt, "Rebase onto primary HEAD "+latestHead) {
			t.Fatalf("expected stale-base prompt with current primary on resume: %s", in.UserPrompt)
		}
		soloGit(t, wt, "rebase", "--onto", latestHead, base)
		return soloSuccess("rebased onto the current primary")
	}}
	svc := &SoloService{Workflow: wf}
	pending, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: repo, WorkItemID: item.ID, MaxIterations: 1, RunnerOverride: fake})
	if err != nil || pending.Run.Status != "merge_pending" || pending.Turns != 1 {
		t.Fatalf("expected preflight to reach merge_pending without calling integration AI: %+v (%v)", pending, err)
	}
	if err := os.Remove(filepath.Join(repo, "feature.txt")); err != nil {
		t.Fatal(err)
	}
	writeSoloFile(t, repo, "other.txt", "concurrent commit")
	soloGit(t, repo, "add", "other.txt")
	soloGit(t, repo, "commit", "-m", "advance primary")
	latestHead = soloGit(t, repo, "rev-parse", "HEAD")
	res, err := svc.Resume(ctx, repo, pending.Run.ID, 0, 0, PacingConfig{}, fake)
	if err != nil || res.Run.Status != "done" || res.Turns != 1 || calls != 2 || res.Run.Worktree.Path != "" {
		t.Fatalf("expected one integration turn on stale resume: %+v (%v)", res, err)
	}
	if parent := soloGit(t, repo, "rev-parse", "HEAD^"); parent != latestHead {
		t.Fatalf("task commit parent is %s, want %s", parent, latestHead)
	}
	snap, err := InspectRun(ctx, wf, repo, res.Run.ID, "")
	if err != nil || len(snap.Turns) != 2 || len(snap.Turns[0].ReceiptIDs) != 1 || len(snap.Turns[1].ReceiptIDs) != 1 || snap.Turns[1].ReceiptIDs[0] == snap.Turns[0].ReceiptIDs[0] {
		t.Fatalf("expected a fresh receipt after the clean rebase: %+v (%v)", snap, err)
	}
}

func TestSoloDoesNotAttachIntegrationWithoutGitWorktree(t *testing.T) {
	for _, test := range []struct {
		name string
		git  bool
	}{{"non-git", false}, {"disabled", true}} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			ws := t.TempDir()
			if test.git {
				ws = initSoloGitRepo(t)
			}
			wf := workflow.NewService()
			defer wf.Close()
			item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
				WorkspaceRoot: ws, Title: "Direct run", Nodes: []workflow.TaskNode{{ID: "n1"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
				if in.ExecutionCwd != ws || strings.Contains(in.UserPrompt, "isolated worktree") {
					t.Fatalf("expected ordinary workspace execution: %+v", in)
				}
				return soloSuccess("checked workspace", "file:README.md")
			}}
			svc := &SoloService{Workflow: wf}
			res, err := svc.Run(ctx, SoloRunInput{
				WorkspaceRoot: ws, WorkItemID: item.ID, MaxIterations: 1, DisableWorktree: test.git, RunnerOverride: fake,
			})
			if err != nil || res.Run.Status != "done" || res.Run.MaxIterations != 1 || res.Turns != 1 {
				t.Fatalf("expected an unmodified Solo run: %+v (%v)", res, err)
			}
			detail, err := wf.GetWorkItem(ctx, ws, item.ID)
			if err != nil || len(detail.Nodes) != 1 {
				t.Fatalf("unexpected integration node: %+v (%v)", detail, err)
			}
		})
	}
}

func TestSoloFastForwardsPrecommittedWorkThroughExistingTerminalGate(t *testing.T) {
	ctx := t.Context()
	repo := initSoloGitRepo(t)
	base := soloGit(t, repo, "rev-parse", "HEAD")
	wf := workflow.NewService()
	defer wf.Close()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		Title:         "Reuse terminal merge gate",
		Nodes: []workflow.TaskNode{
			{ID: "business"},
			{ID: "final", NodeKind: workflow.NodeKindMergeGate, VerifySpec: &workflow.VerifyCommandSpec{Command: "sh", Args: []string{"-c", "test -f existing.txt"}}},
		},
		Edges: []workflow.TaskEdge{{FromNodeID: "business", ToNodeID: "final"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		if !strings.Contains(in.UserPrompt, "Node `business`") {
			t.Fatalf("precommitted work should not use an integration agent: %s", in.UserPrompt)
		}
		writeSoloFile(t, in.ExecutionCwd, "existing.txt", "work")
		soloGit(t, in.ExecutionCwd, "add", "existing.txt")
		soloGit(t, in.ExecutionCwd, "commit", "-m", "existing task commit")
		return soloSuccess("completed task", "file:existing.txt")
	}}
	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: repo, WorkItemID: item.ID, RunnerOverride: fake, MaxIterations: 1})
	if err != nil || res.Run.Status != "done" || res.Turns != 1 || res.Run.MaxIterations != 3 {
		t.Fatalf("expected a host-only fast-forward: %+v (%v)", res, err)
	}
	detail, err := wf.GetWorkItem(ctx, repo, item.ID)
	if err != nil || len(detail.Nodes) != 2 || detail.Nodes[1].ID != "final" || detail.Nodes[1].Status != workflow.NodeDone {
		t.Fatalf("existing gate was not reused: %+v (%v)", detail, err)
	}
	gate := detail.Nodes[1]
	if len(gate.EvidenceRefs) != 1 {
		t.Fatalf("expected a host receipt on the existing gate: %+v", gate)
	}
	verified, err := wf.VerifyReceipt(ctx, repo, gate.EvidenceRefs[0], *gate.VerifySpec)
	if err != nil || !verified.OK || verified.Receipt.NodeID != "final" || verified.Receipt.Cwd == repo {
		t.Fatalf("missing real gate verification: %+v (%v)", verified, err)
	}
	if count := soloGit(t, repo, "rev-list", "--count", base+"..HEAD"); count != "1" {
		t.Fatalf("expected only the existing task commit, got %s", count)
	}
}

func TestSoloIntegrationRejectsMergeCommitEvenAfterAgentPasses(t *testing.T) {
	ctx := t.Context()
	repo := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo, Title: "Require linear history", Nodes: []workflow.TaskNode{{ID: "business"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var primary string
	calls := 0
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		wt := in.ExecutionCwd
		switch calls {
		case 1:
			writeSoloFile(t, wt, "work.txt", "work")
			return soloSuccess("made edits", "file:work.txt")
		case 2:
			soloGit(t, wt, "add", "work.txt")
			soloGit(t, wt, "commit", "-m", "task commit")
			soloGit(t, repo, "commit", "--allow-empty", "-m", "primary advance")
			primary = soloGit(t, repo, "rev-parse", "HEAD")
			soloGit(t, wt, "merge", "--no-ff", "--no-edit", primary)
		case 3:
			if !strings.Contains(in.UserPrompt, "source history contains merge commit") {
				t.Fatalf("merge commit rejection is missing from the retry: %s", in.UserPrompt)
			}
		}
		return soloSuccess("claimed the work was ready")
	}}
	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: repo, WorkItemID: item.ID, RunnerOverride: fake, MaxIterations: 1})
	if err != nil || res.Run.Status != "human-gate" || calls != 3 || !res.Run.Worktree.Preserved || res.Run.Worktree.Integrated {
		t.Fatalf("host accepted a merge commit: %+v (%v)", res, err)
	}
	if head := soloGit(t, repo, "rev-parse", "HEAD"); head != primary {
		t.Fatalf("invalid commit advanced primary to %s", head)
	}
}
