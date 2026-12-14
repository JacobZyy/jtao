package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestEvaluateWorkItemDependenciesLocalOnly(t *testing.T) {
	ctx := t.Context()
	repo := initSoloGitRepo(t)
	bare := t.TempDir()
	soloGit(t, bare, "init", "--bare")
	soloGit(t, repo, "remote", "add", "origin", bare)
	soloGit(t, repo, "push", "-u", "origin", "main")
	writeSoloFile(t, repo, "local.txt", "local delivery")
	soloGit(t, repo, "add", "local.txt")
	soloGit(t, repo, "commit", "-m", "local delivery")
	commit := soloGit(t, repo, "rev-parse", "HEAD")

	wf := workflow.NewService()
	defer wf.Close()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		Title:         "Local delivery",
		IsolationMode: workflow.IsolationWorktree,
		DeliveryMode:  workflow.DeliveryLocalOnly,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, repo, item.ID, workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	db, err := wf.DB(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	run := RunRecord{ID: "run:solo:local", WorkItemID: item.ID, Mode: "solo", Status: "done", Worktree: &runner.WorktreeHandle{Enabled: true}}
	if err := insertRun(ctx, db, run); err != nil {
		t.Fatal(err)
	}
	check := func(require string, satisfied bool) {
		t.Helper()
		result := EvaluateWorkItemDependenciesWithOptions(ctx, wf, repo, []workflow.WorkItemDependency{
			{WorkItemID: item.ID, Require: require},
		}, DependencyEvalOptions{RemoteSync: runner.RemoteSyncOptions{Force: true, WaitBudget: 2 * time.Second}})
		if result.Failed || result.AllSatisfied != satisfied || len(result.Items) != 1 || result.Items[0].Satisfied != satisfied {
			t.Fatalf("require=%s, want satisfied=%t for %+v, got %+v", require, satisfied, run.Worktree, result)
		}
	}

	check("done", true) // Historical local_only run without an integration gate.
	run.Worktree.IntegrationNodeID = "integrate"
	run.Worktree.IntegratedCommit = commit
	run.Worktree.IntegratedBranch = "main"
	if err := updateRun(ctx, db, run); err != nil {
		t.Fatal(err)
	}
	check("done", false)
	run.Worktree.Integrated = true
	if err := updateRun(ctx, db, run); err != nil {
		t.Fatal(err)
	}
	check("done", true)
	check("pushed", false)
	soloGit(t, repo, "push", "origin", "main")
	check("pushed", true)
}

func TestEvaluateWorkItemDependenciesRequirePushedSingleBranchRefspec(t *testing.T) {
	runner.ResetRemoteGitSyncCacheForTest()
	defer runner.ResetRemoteGitSyncCacheForTest()

	ctx := context.Background()
	bare := t.TempDir()
	soloGit(t, bare, "init", "--bare")

	upstreamRepo := initSoloGitRepo(t)
	soloGit(t, upstreamRepo, "remote", "add", "origin", bare)
	soloGit(t, upstreamRepo, "checkout", "-b", "feature-9")
	writeSoloFile(t, upstreamRepo, "base.txt", "base\n")
	soloGit(t, upstreamRepo, "add", "base.txt")
	soloGit(t, upstreamRepo, "commit", "-m", "chore: base")
	soloGit(t, upstreamRepo, "push", "-u", "origin", "feature-9")

	branch := "feature-33"
	soloGit(t, upstreamRepo, "checkout", "-b", branch)
	soloGit(t, upstreamRepo, "push", "-u", "origin", branch)
	soloGit(t, upstreamRepo, "config", "remote.origin.fetch", "+refs/heads/feature-9:refs/remotes/origin/feature-9")

	downstreamRepo := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()

	// 1. Worktree-integrated upstream work item requiring pushed.
	writeSoloFile(t, upstreamRepo, "api.txt", "v1\n")
	soloGit(t, upstreamRepo, "add", "api.txt")
	soloGit(t, upstreamRepo, "commit", "-m", "feat: upstream api")
	commitSHA := soloGit(t, upstreamRepo, "rev-parse", "HEAD")

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: upstreamRepo,
		ID:            "up-wt",
		Title:         "Upstream worktree task",
		IsolationMode: workflow.IsolationWorktree,
		DeliveryMode:  workflow.DeliveryMergeAndPush,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, upstreamRepo, "up-wt", workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	db, err := wf.DB(ctx, upstreamRepo)
	if err != nil {
		t.Fatal(err)
	}
	wtJSON, _ := json.Marshal(runner.WorktreeHandle{
		Enabled:          true,
		Integrated:       true,
		IntegratedCommit: commitSHA,
		IntegratedBranch: branch,
	})
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO runs (id, work_item_id, mode, provider, status, worktree_json, created_at, updated_at)
		VALUES ('run:solo:up-wt', 'up-wt', 'solo', 'codex', 'done', ?, ?, ?)
	`, string(wtJSON), now, now); err != nil {
		t.Fatal(err)
	}

	depWT := []workflow.WorkItemDependency{{
		WorkspaceRoot: upstreamRepo,
		WorkItemID:    "up-wt",
		Require:       "pushed",
	}}

	before := EvaluateWorkItemDependencies(ctx, wf, downstreamRepo, depWT)
	if before.AllSatisfied || len(before.Items) != 1 || before.Items[0].Pushed || before.Items[0].Satisfied {
		t.Fatalf("expected require=pushed unsatisfied before external push, got %+v", before)
	}

	// External git push updates remote, while local refs/remotes/origin/feature-33 remains stale.
	soloGit(t, upstreamRepo, "push", "-u", "origin", branch)

	after := EvaluateWorkItemDependenciesWithOptions(ctx, wf, downstreamRepo, depWT, DependencyEvalOptions{
		RemoteSync: runner.RemoteSyncOptions{WaitBudget: 2 * time.Second, Force: true},
	})
	if !after.AllSatisfied || len(after.Items) != 1 || !after.Items[0].Pushed || !after.Items[0].Satisfied {
		t.Fatalf("expected require=pushed satisfied after external push under single-branch refspec, got %+v", after)
	}

	// 2. Non-worktree (direct) done upstream item requiring pushed.
	if err := os.WriteFile(filepath.Join(upstreamRepo, "direct.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	soloGit(t, upstreamRepo, "add", "direct.txt")
	soloGit(t, upstreamRepo, "commit", "-m", "feat: direct commit")

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: upstreamRepo,
		ID:            "up-direct",
		Title:         "Upstream direct task",
		IsolationMode: workflow.IsolationDirect,
		DeliveryMode:  workflow.DeliveryMergeAndPush,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, upstreamRepo, "up-direct", workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}

	depDirect := []workflow.WorkItemDependency{{
		WorkspaceRoot: upstreamRepo,
		WorkItemID:    "up-direct",
		Require:       "pushed",
	}}
	beforeDirect := EvaluateWorkItemDependenciesWithOptions(ctx, wf, downstreamRepo, depDirect, DependencyEvalOptions{
		RemoteSync: runner.RemoteSyncOptions{WaitBudget: 2 * time.Second, Force: true},
	})
	if beforeDirect.AllSatisfied || beforeDirect.Items[0].Pushed {
		t.Fatalf("expected direct require=pushed unsatisfied before external push, got %+v", beforeDirect)
	}

	soloGit(t, upstreamRepo, "push", "-u", "origin", branch)
	afterDirect := EvaluateWorkItemDependenciesWithOptions(ctx, wf, downstreamRepo, depDirect, DependencyEvalOptions{
		RemoteSync: runner.RemoteSyncOptions{WaitBudget: 2 * time.Second, Force: true},
	})
	if !afterDirect.AllSatisfied || !afterDirect.Items[0].Pushed || !afterDirect.Items[0].Satisfied {
		t.Fatalf("expected direct require=pushed satisfied after external push, got %+v", afterDirect)
	}
}
