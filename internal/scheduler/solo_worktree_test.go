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

	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".jtao/\nnode_modules/\n.env.local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	envToml := filepath.Join(dir, ".codex", "environments", "environment.toml")
	if err := os.MkdirAll(filepath.Dir(envToml), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envToml, []byte("version = 1\n[setup]\nscript = '''\nmkdir -p node_modules/fixture && echo ready > node_modules/fixture/index.js\n'''\n"), 0o644); err != nil {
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
					Args:             []string{"-c", "test -f node_modules/fixture/index.js && test -f delivered.txt"},
					ExpectedExitCode: 0,
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var source string
	calls := 0
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		wt := in.ExecutionCwd
		source = wt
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
	if _, err := os.Stat(filepath.Dir(source)); !os.IsNotExist(err) {
		t.Fatalf("isolated worktree and dependencies still on disk: %v", err)
	}
	stored, err := LatestRun(ctx, wf, repo, res.Run.ID, "")
	if err != nil || stored.Worktree.Path != "" || stored.Worktree.WorkspacePath != "" ||
		stored.Worktree.Preserved || stored.Worktree.CleanupReason != "integrated" ||
		stored.Worktree.IntegratedCommit != res.Run.Worktree.IntegratedCommit {
		t.Fatalf("unexpected persisted cleanup result: %+v, %v", stored, err)
	}
	again, err := svc.Resume(ctx, repo, res.Run.ID, 0, 0, PacingConfig{}, fake)
	if err != nil || again.Run.Status != "done" || again.Turns != 0 || again.Run.Worktree.Path != "" || calls != 2 {
		t.Fatalf("repeated completion should be a no-op: %+v, %v", again, err)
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

func TestSoloLocalOnlyIntegratesOntoAdvancingPrimaryWithoutRemoteAccess(t *testing.T) {
	ctx := t.Context()
	repo := initSoloGitRepo(t)
	bare := t.TempDir()
	soloGit(t, bare, "init", "--bare")
	soloGit(t, repo, "remote", "add", "origin", bare)
	// Make origin/main and its tracking ref differ from the local primary.
	soloGit(t, repo, "checkout", "--detach")
	writeSoloFile(t, repo, "remote.txt", "remote only")
	soloGit(t, repo, "add", "remote.txt")
	soloGit(t, repo, "commit", "-m", "remote change")
	soloGit(t, repo, "push", "origin", "HEAD:refs/heads/main")
	soloGit(t, repo, "checkout", "main")
	soloGit(t, repo, "branch", "--set-upstream-to=origin/main")

	wf := workflow.NewService()
	defer wf.Close()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		Title:         "Local integration",
		IsolationMode: workflow.IsolationWorktree,
		DeliveryMode:  workflow.DeliveryLocalOnly,
		Nodes: []workflow.TaskNode{{
			ID: "business",
			// Advance primary again during post-rebase verification to force a stale-base retry.
			VerifySpec: &workflow.VerifyCommandSpec{
				Command: "sh",
				Args: []string{"-ec", `test -f task.txt
if test -f local.txt && ! test -f late.txt; then
  echo late > "$1/late.txt"
  git -C "$1" add late.txt
  git -C "$1" commit -m "advance during verification"
fi`, "verify", repo},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	trace := filepath.Join(t.TempDir(), "git.trace")
	t.Setenv("GIT_TRACE", trace)
	var source, localHead string
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		if source == "" {
			source = in.ExecutionCwd
			if source == repo || !strings.Contains(in.UserPrompt, "Leave your changes uncommitted") {
				t.Fatalf("expected an isolated business turn, got cwd=%s, prompt=%s", source, in.UserPrompt)
			}
			writeSoloFile(t, source, "task.txt", "local delivery")
			return soloSuccess("wrote task.txt", "file:task.txt")
		}
		if in.ExecutionCwd != source || !strings.Contains(in.UserPrompt, "Node `integrate`") ||
			!strings.Contains(in.UserPrompt, "native git commit") || !strings.Contains(in.UserPrompt, "Do not fetch") {
			t.Fatalf("expected local-only integration instructions: %s", in.UserPrompt)
		}
		soloGit(t, source, "add", "task.txt")
		soloGit(t, source, "commit", "-m", "feat: local delivery")
		writeSoloFile(t, repo, "local.txt", "unpublished local change")
		soloGit(t, repo, "add", "local.txt")
		soloGit(t, repo, "commit", "-m", "local advance")
		localHead = soloGit(t, repo, "rev-parse", "HEAD")
		return soloSuccess("committed task.txt")
	}}
	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: repo, WorkItemID: item.ID, RunnerOverride: fake, MaxIterations: 1})
	if err != nil || res.Run.Status != "done" || res.WorkItem.Status != workflow.WorkDone || res.Turns != 2 {
		t.Fatalf("expected business and integration turns: %+v (%v)", res, err)
	}
	wt := res.Run.Worktree
	head := soloGit(t, repo, "rev-parse", "HEAD")
	if wt == nil || wt.IntegrationNodeID != "integrate" || !wt.Integrated || wt.IntegratedBranch != "main" ||
		wt.IntegratedCommit != head || wt.IntegrationVerifiedHead != head || len(wt.IntegrationReceiptIDs) != 1 {
		t.Fatalf("expected verified local integration at %s: %+v", head, wt)
	}
	if soloGit(t, repo, "rev-parse", "HEAD^^") != localHead || soloGit(t, repo, "show", "HEAD^:late.txt") != "late" {
		t.Fatal("expected the task commit on top of both local advances")
	}
	if diff := soloGit(t, repo, "diff", "--name-only", "HEAD^", "HEAD"); diff != "task.txt" {
		t.Fatalf("unexpected files in the integrated commit: %s", diff)
	}
	if merges := soloGit(t, repo, "rev-list", "--merges", localHead+"..HEAD"); merges != "" {
		t.Fatalf("expected linear local history, found merge commits: %s", merges)
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) || wt.Preserved || wt.Path != "" || wt.WorkspacePath != "" {
		t.Fatalf("isolated worktree was not removed: %+v (%v)", wt, err)
	}
	if list := soloGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "\nworktree ") {
		t.Fatalf("isolated worktree is still registered: %s", list)
	}
	log, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"git fetch", "git push", "git ls-remote"} {
		if strings.Contains(string(log), command) {
			t.Errorf("local_only ran %s", command)
		}
	}
}

func TestSoloIntegratedWorktreePreservation(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"locked", "worktree-locked"},
		{"ignored-file", "ignored-local-files"},
		{"live-process", "active-worktree"},
		{"missing-evidence", "completion-check-failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			repo := initSoloGitRepo(t)
			wf := workflow.NewService()
			defer wf.Close()
			item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
				WorkspaceRoot: repo, Title: "preserve " + tc.name, Nodes: []workflow.TaskNode{{ID: "edit"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var source string
			fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
				source = in.ExecutionCwd
				writeSoloFile(t, source, "feature", "ready")
				soloGit(t, source, "add", "feature")
				soloGit(t, source, "commit", "-m", "feat: deliver feature")
				out, err := soloSuccess("ready", "file:feature")
				switch tc.name {
				case "locked":
					soloGit(t, repo, "worktree", "lock", source)
				case "ignored-file":
					writeSoloFile(t, source, ".env.local", "user settings")
				case "live-process":
					out.TreeAlive = true
				case "missing-evidence":
					return soloSuccess("ready")
				}
				return out, err
			}}
			svc := SoloService{Workflow: wf}
			res, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: repo, WorkItemID: item.ID, RunnerOverride: fake})
			if err != nil || res.Run.Status != "done" || !res.Run.Worktree.Integrated || !strings.Contains(res.FinalNote, tc.reason) {
				t.Fatalf("expected successful integration with preservation: %+v, %v", res, err)
			}
			stored, err := LatestRun(ctx, wf, repo, res.Run.ID, "")
			if err != nil || !stored.Worktree.Preserved || stored.Worktree.CleanupReason != tc.reason ||
				stored.Worktree.Path != source || stored.Worktree.WorkspacePath != filepath.Dir(source) ||
				stored.Worktree.IntegratedCommit != soloGit(t, repo, "rev-parse", "HEAD") {
				t.Fatalf("unexpected preservation record: %+v, %v", stored, err)
			}
			if _, err := os.Stat(filepath.Join(source, "node_modules/fixture/index.js")); err != nil {
				t.Fatalf("dependencies lost: %v", err)
			}
			if tc.name == "ignored-file" {
				if data, err := os.ReadFile(filepath.Join(source, ".env.local")); err != nil || string(data) != "user settings" {
					t.Fatalf("local file changed: %q, %v", data, err)
				}
			}
		})
	}
}

func TestSoloWorktreeMergePendingResumesWithoutModelCall(t *testing.T) {
	for _, mode := range []workflow.DeliveryMode{workflow.DeliveryMergeAndPush, workflow.DeliveryLocalOnly} {
		t.Run(string(mode), func(t *testing.T) { testSoloMergePendingResume(t, mode) })
	}
}

func testSoloMergePendingResume(t *testing.T, mode workflow.DeliveryMode) {
	ctx := context.Background()
	repo := initSoloGitRepo(t)

	wf := workflow.NewService()
	defer wf.Close()

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		ID:            "wi-wt-resume",
		DeliveryMode:  mode,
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
	svc := &SoloService{Workflow: wf}
	const runID = "run:solo:pending"
	calls := 0
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		if calls == 1 {
			if _, err := svc.Resume(ctx, repo, runID, 0, 0, PacingConfig{}, stubAgentRunner{}); err == nil || !strings.Contains(err.Error(), "already held") {
				t.Fatalf("a second worker could reuse the active worktree: %v", err)
			}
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
	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:  repo,
		WorkItemID:     "wi-wt-resume",
		RunID:          runID,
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
	if res.Run.Worktree == nil || !res.Run.Worktree.Preserved || res.Run.Worktree.Path == "" || res.Run.Worktree.CleanupReason != "status-merge_pending" {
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

	if mode == workflow.DeliveryLocalOnly {
		stripped, err := runner.StripWorktreeArtifacts(*res.Run.Worktree)
		if err != nil || len(stripped.StrippedArtifacts) != 1 || stripped.StrippedArtifacts[0] != "node_modules" {
			t.Fatalf("strip: %+v %v", stripped, err)
		}
		res.Run.Worktree = &stripped
		db, err := wf.DB(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		if err := updateRun(ctx, db, res.Run); err != nil {
			t.Fatal(err)
		}
		// A failed setup must leave the persisted marker available for retry.
		hook := filepath.Join(source, ".jtao", "worktree-setup.sh")
		writeSoloFile(t, source, ".jtao/worktree-setup.sh", "exit 42")
		if _, err := svc.Resume(ctx, repo, res.Run.ID, 0, 0, PacingConfig{}, fake); err == nil || !strings.Contains(err.Error(), "restore stripped dependencies") {
			t.Fatalf("expected restore failure: %v", err)
		}
		if err := os.Remove(hook); err != nil {
			t.Fatal(err)
		}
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
	if len(resumed.Run.Worktree.StrippedArtifacts) != 0 || resumed.Run.Worktree.StrippedAt != "" {
		t.Fatal("resume retained stripped markers")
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

func TestSoloResumeAutoRebasesCleanStalePendingCommitZeroToken(t *testing.T) {
	ctx := t.Context()
	repo := initSoloGitRepo(t)
	writeSoloFile(t, repo, "feature.txt", "operator edits")
	wf := workflow.NewService()
	defer wf.Close()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		Title:         "Auto-rebase clean stale pending commit",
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
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		if calls > 1 {
			t.Fatalf("clean stale-base resume unexpectedly called the model: %s", in.UserPrompt)
		}
		wt := in.ExecutionCwd
		writeSoloFile(t, wt, "feature.txt", "feature")
		soloGit(t, wt, "add", "feature.txt")
		soloGit(t, wt, "commit", "-m", "existing task commit")
		return soloSuccess("already committed", "file:feature.txt")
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
	latestHead := soloGit(t, repo, "rev-parse", "HEAD")

	res, err := svc.Resume(ctx, repo, pending.Run.ID, 0, 0, PacingConfig{}, fake)
	if err != nil || res.Run.Status != "done" || res.Turns != 0 || calls != 1 || res.Run.Worktree.Path != "" {
		t.Fatalf("expected zero-token host auto-rebase on clean stale resume: %+v (%v)", res, err)
	}
	if parent := soloGit(t, repo, "rev-parse", "HEAD^"); parent != latestHead {
		t.Fatalf("task commit parent is %s, want %s", parent, latestHead)
	}
	if _, err := os.Stat(pending.Run.Worktree.WorkspacePath); !os.IsNotExist(err) {
		t.Fatalf("rebased worktree still exists: %v", err)
	}
	snap, err := InspectRun(ctx, wf, repo, res.Run.ID, "")
	if err != nil || len(snap.Turns) != 1 || len(snap.Turns[0].ReceiptIDs) != 1 {
		t.Fatalf("expected single business turn with receipt: %+v (%v)", snap, err)
	}
	detail, err := wf.GetWorkItem(ctx, repo, item.ID)
	if err != nil || len(detail.Nodes) != 2 || len(detail.Nodes[1].EvidenceRefs) != 1 {
		t.Fatalf("expected fresh receipt on integration gate: %+v (%v)", detail, err)
	}
	gateRef := detail.Nodes[1].EvidenceRefs[0]
	if gateRef == snap.Turns[0].ReceiptIDs[0] {
		t.Fatalf("expected fresh post-rebase receipt, got stale receipt %s", gateRef)
	}
	verified, err := wf.VerifyReceipt(ctx, repo, gateRef, *detail.Nodes[0].VerifySpec)
	if err != nil || !verified.OK {
		t.Fatalf("expected verified post-rebase receipt, got %+v (%v)", verified, err)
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
				Args:    []string{"-c", "grep -q feature feature.txt"},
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
			writeSoloFile(t, wt, "feature.txt", "feature\n")
			soloGit(t, wt, "add", "feature.txt")
			soloGit(t, wt, "commit", "-m", "existing task commit")
			return soloSuccess("already committed", "file:feature.txt")
		}
		if calls != 2 || latestHead == "" || !strings.Contains(in.UserPrompt, "Rebase onto primary HEAD "+latestHead) || !strings.Contains(in.UserPrompt, "Merge conflict in feature.txt") {
			t.Fatalf("expected conflicted stale-base prompt with current primary on resume: %s", in.UserPrompt)
		}
		if runner.IsRebaseInProgress(wt) {
			t.Fatalf("expected host to abort failed auto-rebase before invoking agent")
		}
		cmd := exec.Command("git", "rebase", "--onto", latestHead, base)
		cmd.Dir = wt
		if out, err := cmd.CombinedOutput(); err == nil || !runner.IsRebaseInProgress(wt) {
			t.Fatalf("expected rebase conflict on feature.txt, got %v\n%s", err, out)
		}
		writeSoloFile(t, wt, "feature.txt", "primary feature\nfeature\n")
		soloGit(t, wt, "add", "feature.txt")
		soloGit(t, wt, "-c", "core.editor=true", "rebase", "--continue")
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
	writeSoloFile(t, repo, "feature.txt", "primary feature\n")
	soloGit(t, repo, "add", "feature.txt")
	soloGit(t, repo, "commit", "-m", "advance primary with conflicting feature.txt")
	latestHead = soloGit(t, repo, "rev-parse", "HEAD")
	res, err := svc.Resume(ctx, repo, pending.Run.ID, 0, 0, PacingConfig{}, fake)
	if err != nil || res.Run.Status != "done" || res.Turns != 1 || calls != 2 || res.Run.Worktree.Path != "" {
		t.Fatalf("expected one integration turn on conflicted stale resume: %+v (%v)", res, err)
	}
	if parent := soloGit(t, repo, "rev-parse", "HEAD^"); parent != latestHead {
		t.Fatalf("task commit parent is %s, want %s", parent, latestHead)
	}
	snap, err := InspectRun(ctx, wf, repo, res.Run.ID, "")
	if err != nil || len(snap.Turns) != 2 || len(snap.Turns[0].ReceiptIDs) != 1 || len(snap.Turns[1].ReceiptIDs) != 1 || snap.Turns[1].ReceiptIDs[0] == snap.Turns[0].ReceiptIDs[0] {
		t.Fatalf("expected a fresh receipt after the conflict resolution rebase: %+v (%v)", snap, err)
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

func TestSoloBranchReleaseCommitsWithoutIntegrating(t *testing.T) {
	repo := initSoloGitRepo(t)
	initialHead := soloGit(t, repo, "rev-parse", "HEAD")
	wf := workflow.NewService()
	t.Cleanup(func() { _ = wf.Close() })
	ctx := t.Context()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		Title:         "Deliver on branch",
		SetActive:     true,
		Nodes: []workflow.TaskNode{{
			ID: "build", VerifySpec: &workflow.VerifyCommandSpec{Command: "test", Args: []string{"-f", "deliver.txt"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := &SoloService{Workflow: wf}
	var source string
	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot: repo, WorkItemID: item.ID, DeliveryMode: workflow.DeliveryBranchRelease,
		RunnerOverride: stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			if in.ExecutionCwd == repo || !strings.Contains(in.UserPrompt, "release branch") {
				t.Fatalf("expected branch-release worktree execution, got %+v", in)
			}
			source = in.ExecutionCwd
			writeSoloFile(t, in.ExecutionCwd, "deliver.txt", "release output")
			return soloSuccess("built release branch contents")
		}},
	})
	if err != nil || res.Run.Status != "done" || res.Turns != 1 {
		t.Fatalf("branch release did not complete: %+v, %v", res, err)
	}
	wt := res.Run.Worktree
	if wt == nil || wt.Preserved || wt.Path != "" || wt.WorkspacePath != "" || wt.Integrated || wt.IntegrationNodeID != "" || wt.CleanupReason != "branch-released" {
		t.Fatalf("unexpected release worktree: %+v", wt)
	}
	detail, err := wf.GetWorkItem(ctx, repo, item.ID)
	if err != nil || detail == nil || len(detail.Nodes) != 1 || detail.IsActive || detail.DeliveryMode != workflow.DeliveryBranchRelease ||
		detail.DeliveryState != workflow.DeliveryReadyForRelease || detail.DeliveryRef == "" {
		t.Fatalf("unexpected persisted branch delivery: %+v, %v", detail, err)
	}
	if _, err := os.Stat(filepath.Dir(source)); !os.IsNotExist(err) {
		t.Fatalf("release worktree still exists: %s (%v)", source, err)
	}
	if tip := soloGit(t, repo, "rev-parse", "refs/heads/"+detail.DeliveryRef); tip == initialHead {
		t.Fatal("release branch lacks a new commit")
	}
	if output := soloGit(t, repo, "show", detail.DeliveryRef+":deliver.txt"); output != "release output" {
		t.Fatalf("release branch does not contain the verified change: %q", output)
	}
	if head := soloGit(t, repo, "rev-parse", "HEAD"); head != initialHead {
		t.Fatalf("primary advanced during branch release: %s -> %s", initialHead, head)
	}
	if eval := EvaluateWorkItemDependencies(ctx, wf, repo, []workflow.WorkItemDependency{{WorkItemID: item.ID}}); !eval.AllSatisfied {
		t.Fatalf("branch release did not satisfy a done dependency: %+v", eval)
	}

	resumed, err := svc.Resume(ctx, repo, res.Run.ID, 0, time.Minute, PacingConfig{}, stubAgentRunner{fn: func(context.Context, runner.RunTurnInput) (runner.RunTurnResult, error) {
		t.Fatal("resuming a completed branch release must not invoke the agent")
		return runner.RunTurnResult{}, nil
	}})
	if err != nil || resumed.Run.Status != "done" || resumed.WorkItem.DeliveryRef != detail.DeliveryRef {
		t.Fatalf("branch release was not retained on resume: %+v, %v", resumed, err)
	}
}

func TestSoloBranchReleaseResumesAfterCommitHookFailure(t *testing.T) {
	repo := initSoloGitRepo(t)
	hook := filepath.Join(repo, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'release hook rejected commit' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	wf := workflow.NewService()
	t.Cleanup(func() { _ = wf.Close() })
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo, Title: "Release after hook retry", DeliveryMode: workflow.DeliveryBranchRelease,
		Nodes: []workflow.TaskNode{{ID: "edit"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := &SoloService{Workflow: wf}
	input := SoloRunInput{
		WorkspaceRoot: repo, WorkItemID: item.ID,
		RunnerOverride: stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			writeSoloFile(t, in.ExecutionCwd, "output.txt", "verified changes")
			return soloSuccess("verified changes", "file:output.txt")
		}},
	}
	first, err := svc.Run(ctx, input)
	if err != nil || first.Run.Status != "blocked" || first.WorkItem.DeliveryRef != "" ||
		first.Run.Worktree == nil || !first.Run.Worktree.Preserved || !strings.Contains(first.FinalNote, "release hook rejected commit") {
		t.Fatalf("failed delivery should preserve the worktree without marking readiness: %+v, %v", first, err)
	}
	if _, err := svc.Run(ctx, input); err == nil || !strings.Contains(err.Error(), first.Run.ID) {
		t.Fatalf("a new run should direct the operator back to the preserved worktree, got %v", err)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	resumed, err := svc.Resume(ctx, repo, first.Run.ID, 0, time.Minute, PacingConfig{}, stubAgentRunner{fn: func(context.Context, runner.RunTurnInput) (runner.RunTurnResult, error) {
		t.Fatal("retrying branch delivery must not rerun completed nodes")
		return runner.RunTurnResult{}, nil
	}})
	if err != nil || resumed.Run.Status != "done" || resumed.Turns != 0 ||
		resumed.WorkItem.DeliveryState != workflow.DeliveryReadyForRelease {
		t.Fatalf("resume did not finish delivery: %+v, %v", resumed, err)
	}
	if got := soloGit(t, repo, "show", resumed.WorkItem.DeliveryRef+":output.txt"); got != "verified changes" {
		t.Fatalf("resumed release lost verified changes: %q", got)
	}
}

func TestSoloWorkspacePoliciesSkipGitIntegration(t *testing.T) {
	for _, test := range []struct {
		name      string
		isolation workflow.IsolationMode
		delivery  workflow.DeliveryMode
		readOnly  bool
	}{
		{name: "direct", isolation: workflow.IsolationDirect},
		{name: "direct local only", isolation: workflow.IsolationDirect, delivery: workflow.DeliveryLocalOnly},
		{name: "readonly", isolation: workflow.IsolationReadOnly, readOnly: true},
		{name: "report only", isolation: workflow.IsolationWorktree, delivery: workflow.DeliveryReportOnly, readOnly: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := initSoloGitRepo(t)
			wf := workflow.NewService()
			t.Cleanup(func() { _ = wf.Close() })
			ctx := t.Context()
			item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
				WorkspaceRoot: repo, Title: "Check workspace", IsolationMode: test.isolation,
				Nodes: []workflow.TaskNode{
					{ID: "inspect"},
					{ID: "integrate", NodeKind: workflow.NodeKindMergeGate, Role: workflow.IntegratorRole},
				},
				Edges: []workflow.TaskEdge{{FromNodeID: "inspect", ToNodeID: "integrate"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			svc := &SoloService{Workflow: wf}
			res, err := svc.Run(ctx, SoloRunInput{
				WorkspaceRoot: repo, WorkItemID: item.ID, DeliveryMode: test.delivery, MaxIterations: 1,
				RunnerOverride: stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
					if in.ExecutionCwd != repo || (in.SandboxMode == "read-only") != test.readOnly ||
						!strings.Contains(in.UserPrompt, "Node `inspect`") {
						t.Fatalf("unexpected agent turn: %+v", in)
					}
					return soloSuccess("inspected workspace", "file:.gitignore")
				}},
			})
			if err != nil || res.Run.Status != "done" || res.Run.Worktree != nil || res.Turns != 1 {
				t.Fatalf("unexpected workspace run: %+v, %v", res, err)
			}
			detail, err := wf.GetWorkItem(ctx, repo, item.ID)
			if err != nil || len(detail.Nodes) != 2 || detail.Nodes[1].Status != workflow.NodeSkipped || detail.DeliveryState != "" {
				t.Fatalf("unexpected graph or delivery state: %+v, %v", detail, err)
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

func TestSoloIntegrationAutoSyncsRemoteAheadWithoutInterruption(t *testing.T) {
	ctx := t.Context()
	bare := t.TempDir()
	soloGit(t, bare, "init", "--bare")

	repo := initSoloGitRepo(t)
	soloGit(t, repo, "remote", "add", "origin", bare)
	soloGit(t, repo, "push", "-u", "origin", "main")

	peer := t.TempDir()
	soloGit(t, peer, "clone", bare, ".")
	soloGit(t, peer, "config", "user.name", "Peer User")
	soloGit(t, peer, "config", "user.email", "peer@example.com")

	wf := workflow.NewService()
	defer wf.Close()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		Title:         "Auto sync remote ahead",
		Nodes: []workflow.TaskNode{{
			ID: "business",
			VerifySpec: &workflow.VerifyCommandSpec{
				Command: "sh",
				Args:    []string{"-c", "test -f pricing.txt"},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	var remoteHead string
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		wt := in.ExecutionCwd
		if calls == 1 {
			writeSoloFile(t, wt, "pricing.txt", "fixed pricing\n")
			return soloSuccess("updated pricing", "file:pricing.txt")
		}
		if calls == 2 {
			soloGit(t, wt, "add", "pricing.txt")
			soloGit(t, wt, "commit", "-m", "fix: pricing modal")
			// Peer pushes two unrelated commits to origin/main before host fast-forwards.
			writeSoloFile(t, peer, "export.txt", "order export\n")
			soloGit(t, peer, "add", "export.txt")
			soloGit(t, peer, "commit", "-m", "feat: order export")
			writeSoloFile(t, peer, "gateway.txt", "file gateway\n")
			soloGit(t, peer, "add", "gateway.txt")
			soloGit(t, peer, "commit", "-m", "fix: file gateway")
			soloGit(t, peer, "push", "origin", "main")
			remoteHead = soloGit(t, peer, "rev-parse", "HEAD")
			return soloSuccess("committed pricing fix")
		}
		t.Fatalf("unexpected model turn %d after clean remote ahead: %s", calls, in.UserPrompt)
		return runner.RunTurnResult{}, nil
	}}

	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: repo, WorkItemID: item.ID, RunnerOverride: fake, MaxIterations: 1})
	if err != nil || res.Run.Status != "done" || res.WorkItem.Status != workflow.WorkDone || calls != 2 || res.Run.Worktree.Path != "" {
		t.Fatalf("expected clean remote-ahead integration in 2 turns, got %+v (%v)", res, err)
	}
	if parent := soloGit(t, repo, "rev-parse", "HEAD^"); parent != remoteHead {
		t.Fatalf("expected integrated commit parent %s == remoteHead %s", parent, remoteHead)
	}
	for _, f := range []string{"export.txt", "gateway.txt", "pricing.txt"} {
		if _, err := os.Stat(filepath.Join(repo, f)); err != nil {
			t.Fatalf("expected %s in primary worktree: %v", f, err)
		}
	}
	snap, err := InspectRun(ctx, wf, repo, res.Run.ID, "")
	if err != nil || len(snap.Turns) != 2 || len(snap.Turns[1].ReceiptIDs) != 1 || snap.Turns[1].ReceiptIDs[0] == snap.Turns[0].ReceiptIDs[0] {
		t.Fatalf("expected fresh post-rebase verification receipt, got %+v (%v)", snap, err)
	}
	pushRes, err := runner.PushPrimaryWorktree(ctx, repo)
	if err != nil || pushRes.RebasedOntoUpstream {
		t.Fatalf("expected immediate clean push after integration, got %+v (%v)", pushRes, err)
	}
}

func TestSoloIntegrationAutoSyncsDivergedPrimaryAndRemote(t *testing.T) {
	ctx := t.Context()
	bare := t.TempDir()
	soloGit(t, bare, "init", "--bare")

	repo := initSoloGitRepo(t)
	soloGit(t, repo, "remote", "add", "origin", bare)
	soloGit(t, repo, "push", "-u", "origin", "main")

	peer := t.TempDir()
	soloGit(t, peer, "clone", bare, ".")
	soloGit(t, peer, "config", "user.name", "Peer User")
	soloGit(t, peer, "config", "user.email", "peer@example.com")
	writeSoloFile(t, peer, "remote-a.txt", "remote a\n")
	soloGit(t, peer, "add", "remote-a.txt")
	soloGit(t, peer, "commit", "-m", "feat: remote a")
	writeSoloFile(t, peer, "remote-b.txt", "remote b\n")
	soloGit(t, peer, "add", "remote-b.txt")
	soloGit(t, peer, "commit", "-m", "feat: remote b")
	soloGit(t, peer, "push", "origin", "main")

	// Local primary also has an unpushed commit L1 (branch already diverged from origin/main).
	writeSoloFile(t, repo, "local-l1.txt", "local l1\n")
	soloGit(t, repo, "add", "local-l1.txt")
	soloGit(t, repo, "commit", "-m", "feat: local unpushed l1")
	localL1 := soloGit(t, repo, "rev-parse", "HEAD")

	wf := workflow.NewService()
	defer wf.Close()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		Title:         "Auto sync diverged primary and remote",
		Nodes: []workflow.TaskNode{{
			ID: "business",
			VerifySpec: &workflow.VerifyCommandSpec{
				Command: "sh",
				Args:    []string{"-c", "test -f task.txt && test -f local-l1.txt"},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		wt := in.ExecutionCwd
		if calls == 1 {
			writeSoloFile(t, wt, "task.txt", "task change\n")
			return soloSuccess("wrote task.txt", "file:task.txt")
		}
		if calls == 2 {
			soloGit(t, wt, "add", "task.txt")
			soloGit(t, wt, "commit", "-m", "feat: task commit")
			return soloSuccess("committed task.txt")
		}
		t.Fatalf("unexpected extra model turn %d: %s", calls, in.UserPrompt)
		return runner.RunTurnResult{}, nil
	}}

	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: repo, WorkItemID: item.ID, RunnerOverride: fake, MaxIterations: 1})
	if err != nil || res.Run.Status != "done" || res.WorkItem.Status != workflow.WorkDone || calls != 2 {
		t.Fatalf("expected diverged integration to succeed automatically, got %+v (%v)", res, err)
	}
	for _, f := range []string{"remote-a.txt", "remote-b.txt", "local-l1.txt", "task.txt"} {
		if _, err := os.Stat(filepath.Join(repo, f)); err != nil {
			t.Fatalf("expected %s in primary after diverged sync: %v", f, err)
		}
	}
	if !runner.IsCommitOnHead(repo, localL1) {
		t.Fatalf("expected local commit %s preserved on primary HEAD", localL1)
	}
	if _, err := runner.PushPrimaryWorktree(ctx, repo); err != nil {
		t.Fatalf("expected direct push after diverged sync: %v", err)
	}
}

func TestSoloIntegrationStopsOnlyOnBusinessLogicConflictNeedsInput(t *testing.T) {
	for _, mode := range []workflow.DeliveryMode{workflow.DeliveryMergeAndPush, workflow.DeliveryLocalOnly} {
		t.Run(string(mode), func(t *testing.T) { testSoloIntegrationConflict(t, mode) })
	}
}

func testSoloIntegrationConflict(t *testing.T, mode workflow.DeliveryMode) {
	ctx := t.Context()
	repo := initSoloGitRepo(t)
	writeSoloFile(t, repo, "rule.go", "package rule\nfunc Allowed(a, b int) bool { return a > 0 }\n")
	soloGit(t, repo, "add", "rule.go")
	soloGit(t, repo, "commit", "-m", "add rule")
	base := soloGit(t, repo, "rev-parse", "HEAD")

	wf := workflow.NewService()
	defer wf.Close()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		Title:         "Stop only on business logic conflict",
		DeliveryMode:  mode,
		Nodes:         []workflow.TaskNode{{ID: "business"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		wt := in.ExecutionCwd
		if calls == 1 {
			writeSoloFile(t, wt, "rule.go", "package rule\nfunc Allowed(a, b int) bool { return a == b }\n")
			return soloSuccess("changed rule to A == B", "file:rule.go")
		}
		if calls == 2 {
			soloGit(t, wt, "add", "rule.go")
			soloGit(t, wt, "commit", "-m", "feat: require A == B")
			// Advance primary with an incompatible business rule on the exact same line.
			writeSoloFile(t, repo, "rule.go", "package rule\nfunc Allowed(a, b int) bool { return a != b }\n")
			soloGit(t, repo, "add", "rule.go")
			soloGit(t, repo, "commit", "-m", "feat: require A != B")
			return soloSuccess("committed business change")
		}
		if calls == 3 {
			for _, want := range []string{
				"Autonomously resolve ALL technical integration issues",
				"mutually exclusive business-logic contradiction",
				"A == B",
				"A != B",
				"Merge conflict in rule.go",
			} {
				if !strings.Contains(in.UserPrompt, want) {
					t.Fatalf("integration prompt missing %q: %s", want, in.UserPrompt)
				}
			}
			return runner.RunTurnResult{
				ParsedJSON: map[string]any{
					"outcome":      "blocked",
					"summary":      "mutually exclusive business logic on rule.go",
					"evidenceRefs": []string{"file:rule.go"},
					"selfReport": map[string]any{
						"progressMade":  false,
						"blockerKind":   "needs-input",
						"blockedReason": "Business logic conflict in rule.go: primary requires A != B while worktree requires A == B",
						"summary":       "cannot preserve both A == B and A != B",
					},
				},
			}, nil
		}
		t.Fatalf("unexpected retry %d after needs-input business conflict", calls)
		return runner.RunTurnResult{}, nil
	}}

	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: repo, WorkItemID: item.ID, RunnerOverride: fake, MaxIterations: 1})
	if err != nil {
		t.Fatalf("SoloService.Run: %v", err)
	}
	if res.Run.Status != "human-gate" || calls != 3 || !res.Run.Worktree.Preserved || res.Run.Worktree.Integrated {
		t.Fatalf("expected immediate human-gate halt without blind retries, got %+v", res)
	}
	if !strings.Contains(res.FinalNote, "A != B") || !strings.Contains(res.FinalNote, "A == B") {
		t.Fatalf("expected conflict details in finalNote, got %q", res.FinalNote)
	}
	if head := soloGit(t, repo, "rev-parse", "HEAD^"); head != base {
		t.Fatalf("expected primary to remain at its single commit above base, got parent %s", head)
	}
}

func TestSoloPrimaryOpenPRPublishesOffMain(t *testing.T) {
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_NAMESPACE"} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	repo := initSoloGitRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, ".jtao"), 0755); err != nil {
		t.Fatal(err)
	}
	writeSoloFile(t, repo, ".jtao/project.json", `{"finishActions":[{"id":"pr","kind":"open_pr","primary":true}]}`)
	soloGit(t, repo, "switch", "--detach")
	writeSoloFile(t, repo, "upstream", "base")
	soloGit(t, repo, "add", "upstream")
	soloGit(t, repo, "commit", "-m", "upstream")
	base := soloGit(t, repo, "rev-parse", "HEAD")
	soloGit(t, repo, "update-ref", "refs/remotes/origin/main", base)
	soloGit(t, repo, "switch", "main")
	wf := workflow.NewService()
	defer wf.Close()
	ctx := t.Context()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: repo, Title: "publish", Nodes: []workflow.TaskNode{{ID: "business", VerifySpec: &workflow.VerifyCommandSpec{Command: "test", Args: []string{"-f", "delivery"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		dir := in.ExecutionCwd
		if dir == repo || soloGit(t, dir, "rev-parse", "HEAD") != base {
			t.Fatal("wrong isolated base")
		}
		if strings.Contains(in.UserPrompt, "Node `integrate`") {
			soloGit(t, dir, "add", "delivery")
			soloGit(t, dir, "commit", "-m", "deliver")
			return soloSuccess("committed")
		}
		writeSoloFile(t, dir, "delivery", "ready")
		return soloSuccess("delivered", "file:delivery")
	}}
	svc := SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: repo, WorkItemID: item.ID, MaxIterations: 1, RunnerOverride: fake})
	if err != nil || res.Run.Status != "done" || soloGit(t, repo, "rev-parse", "main") != base || !strings.HasPrefix(soloGit(t, repo, "branch", "--show-current"), "jtao/publish-") {
		t.Fatalf("publish failed: %v %s", err, res.FinalNote)
	}
}
