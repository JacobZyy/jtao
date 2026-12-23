package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func cleanupFixture(t *testing.T) (string, *workflow.SQLiteService, string) {
	t.Helper()
	repo := initSoloGitRepo(t)
	wf := workflow.NewService()
	t.Cleanup(func() { _ = wf.Close() })
	item, err := wf.CreateWorkItem(t.Context(), workflow.CreateWorkItemInput{WorkspaceRoot: repo, Title: "cleanup", Nodes: []workflow.TaskNode{{ID: "build", CanEditFiles: true}}})
	if err != nil {
		t.Fatal(err)
	}
	return repo, wf, item.ID
}

func recordCheckout(t *testing.T, root string, wf *workflow.SQLiteService, id, status string) RunRecord {
	t.Helper()
	run := RunRecord{ID: newRunID("run:solo"), Mode: "solo", WorkItemID: id, Status: status, MaxIterations: 5}
	h, err := (runner.WorktreeManager{}).Prepare(root, run.ID, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	run.Worktree = &h
	db, err := wf.DB(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	if err := insertRun(t.Context(), db, run); err != nil {
		t.Fatal(err)
	}
	return run
}

func TestTerminalWorktreeCleanup(t *testing.T) {
	for _, action := range []string{"cancelled", "archived"} {
		t.Run(action, func(t *testing.T) {
			root, wf, id := cleanupFixture(t)
			ctx := t.Context()
			runs := []RunRecord{recordCheckout(t, root, wf, id, "blocked"), recordCheckout(t, root, wf, id, "failed")}
			for _, r := range runs {
				writeSoloFile(t, r.Worktree.Path, "dirty", "changes")
			}
			if action == "archived" {
				if _, err := wf.SetWorkItemStatus(ctx, root, id, workflow.WorkDone, true); err != nil {
					t.Fatal(err)
				}
				if _, err := ArchiveWorkItem(ctx, wf, root, id, true); err != nil {
					t.Fatal(err)
				}
			} else if _, err := CancelWorkItem(ctx, wf, root, id, "", ""); err != nil {
				t.Fatal(err)
			}
			db, _ := wf.DB(ctx, root)
			for _, r := range runs {
				stored, err := loadRun(ctx, db, r.ID)
				if err != nil || stored.Worktree.Path != "" || stored.Worktree.CleanupReason != action {
					t.Fatalf("persisted run %+v, %v", stored, err)
				}
				if _, err := os.Stat(r.Worktree.WorkspacePath); !os.IsNotExist(err) {
					t.Fatalf("checkout retained: %v", err)
				}
			}
		})
	}
}

func TestSweepTerminalWorktrees(t *testing.T) {
	root, wf, id := cleanupFixture(t)
	ctx := t.Context()
	r := recordCheckout(t, root, wf, id, "done")
	db, _ := wf.DB(ctx, root)
	sweep := func(dry bool, candidates, removed int) {
		t.Helper()
		result, err := SweepTerminalWorktrees(ctx, wf, root, dry)
		if err != nil || len(result.Candidates) != candidates || result.Removed != removed {
			t.Fatalf("sweep %+v, %v", result, err)
		}
	}
	for _, state := range []workflow.WorkItemStatus{workflow.WorkBlocked, workflow.WorkMergePending, workflow.WorkDone} {
		if _, err := wf.SetWorkItemStatus(ctx, root, id, state, true); err != nil {
			t.Fatal(err)
		}
		sweep(false, 0, 0)
	}
	r.Worktree.Integrated = true
	if err := updateRun(ctx, db, r); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"blocked", "failed", "merge_pending", "stopped"} {
		r.Status = status
		if err := updateRun(ctx, db, r); err != nil {
			t.Fatal(err)
		}
		sweep(false, 0, 0)
	}
	r.Status = "done"
	if err := updateRun(ctx, db, r); err != nil {
		t.Fatal(err)
	}
	lease, err := AcquireLease(ctx, db, "workitem:"+id, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	sweep(false, 0, 0)
	lease.Release()
	sweep(true, 1, 0)
	if _, err := os.Stat(r.Worktree.Path); err != nil {
		t.Fatal(err)
	}
	sweep(false, 1, 1)
	sweep(false, 0, 0)
}

func TestLiveWorkerCancelCleanup(t *testing.T) {
	for _, mode := range []string{"solo", "team"} {
		t.Run(mode, func(t *testing.T) {
			root, wf, id := cleanupFixture(t)
			ctx := t.Context()
			var path string
			agent := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
				path = in.ExecutionCwd
				if path == root || path == "" {
					t.Errorf("no isolated checkout")
					return soloSuccess("no checkout")
				}
				writeSoloFile(t, path, "dirty", "partial")
				// Keep the lease held beyond the operator's wait window.
				if _, err := CancelWorkItem(ctx, wf, root, id, "", ""); err != nil {
					t.Error(err)
				}
				if _, err := os.Stat(path); err != nil {
					t.Errorf("premature cleanup: %v", err)
				}
				return soloSuccess("late response")
			}}
			if mode == "solo" {
				_, err := (&SoloService{Workflow: wf}).Run(ctx, SoloRunInput{WorkspaceRoot: root, WorkItemID: id, IsolationMode: workflow.IsolationWorktree, RunnerOverride: agent})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				_, err := (&TeamService{Workflow: wf}).Run(ctx, TeamRunInput{WorkspaceRoot: root, WorkItemID: id, UseWorktree: true, RunnerOverride: agent})
				if err != nil {
					t.Fatal(err)
				}
			}
			item, err := wf.GetWorkItem(ctx, root, id)
			if err != nil || item.Status != workflow.WorkCancelled || path == "" {
				t.Fatalf("item %+v, %v", item, err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("worker left %s: %v", path, err)
			}
		})
	}
}

func TestRetryFailedPreparationCleanup(t *testing.T) {
	for _, reason := range []string{"setup-failed", "prepare-failed"} {
		t.Run(reason, func(t *testing.T) {
			root, wf, id := cleanupFixture(t)
			ctx := t.Context()
			r := recordCheckout(t, root, wf, id, "failed")
			r.Worktree.CleanupReason = reason
			db, _ := wf.DB(ctx, root)
			if err := updateRun(ctx, db, r); err != nil {
				t.Fatal(err)
			}
			called := false
			_, err := (&SoloService{Workflow: wf}).Resume(ctx, root, r.ID, 5, time.Minute, PacingConfig{}, stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
				called = true
				if _, err := os.Stat(r.Worktree.Path); !os.IsNotExist(err) {
					t.Fatal("old checkout retained")
				}
				return soloSuccess("retry")
			}})
			if err != nil || !called {
				t.Fatalf("resume: %v, called=%t", err, called)
			}
		})
	}
}

func TestTeamWorktreeTerminalExit(t *testing.T) {
	root, wf, id := cleanupFixture(t)
	ctx := t.Context()
	res, err := (&TeamService{Workflow: wf}).Run(ctx, TeamRunInput{WorkspaceRoot: root, WorkItemID: id, UseWorktree: true, RunnerOverride: stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		current, err := LatestRun(ctx, wf, root, "", id)
		if err != nil || current == nil || current.TeamWorktrees["build"] == nil || current.TeamWorktrees["build"].Path != in.ExecutionCwd {
			t.Errorf("missing active checkout: %+v %v", current, err)
		}
		return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "verified"}}, nil
	}}})
	if err != nil || !res.OK {
		t.Fatalf("team: %+v %v", res, err)
	}
	stored, err := LatestRun(ctx, wf, root, res.Run.ID, id)
	if err != nil || stored.TeamWorktrees["build"] == nil || stored.TeamWorktrees["build"].Path != "" || stored.TeamWorktrees["build"].CleanupReason != "no-output" {
		t.Fatalf("team checkout: %+v %v", stored, err)
	}
}

func TestSweepAllWorkspacesStripStale(t *testing.T) {
	root, wf, id := cleanupFixture(t)
	ctx := t.Context()
	r := recordCheckout(t, root, wf, id, "blocked")
	cache := filepath.Join(r.Worktree.Path, "node_modules")
	if err := os.MkdirAll(cache, 0755); err != nil {
		t.Fatal(err)
	}
	writeSoloFile(t, cache, "pkg", "hello")
	writeSoloFile(t, r.Worktree.Path, "source", "keep")
	db, err := wf.DB(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	sweep := func(dry bool) WorktreeSweepResult {
		t.Helper()
		got, err := SweepAllWorkspaces(ctx, wf, []string{root, root, t.TempDir()}, dry, true)
		if err != nil || len(got.Workspaces) != 2 || got.Removed != 0 {
			t.Fatalf("%+v %v", got, err)
		}
		return got
	}
	if got := sweep(false); len(got.Candidates) != 0 {
		t.Fatal(got)
	}
	if _, err := db.Exec("UPDATE runs SET updated_at=datetime('now','-2 days') WHERE id=?", r.ID); err != nil {
		t.Fatal(err)
	}
	lease, err := AcquireLease(ctx, db, "workitem:"+id, "worker")
	if err != nil {
		t.Fatal(err)
	}
	got := sweep(false)
	lease.Release()
	if len(got.Candidates) != 0 {
		t.Fatal(got)
	}
	if got := sweep(true); len(got.Candidates) != 1 || got.StrippedCount != 0 {
		t.Fatal(got)
	}
	if got := sweep(false); got.StrippedCount != 1 || got.FreedBytes < 5 {
		t.Fatal(got)
	}
	stored, err := loadRun(ctx, db, r.ID)
	if err != nil || stored.Worktree.StrippedAt == "" || stored.Worktree.Path != r.Worktree.Path {
		t.Fatal(stored, err)
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.Worktree.Path, "source")); err != nil {
		t.Fatal(err)
	}
}

func TestSweepGhostOwnership(t *testing.T) {
	root, wf, id := cleanupFixture(t)
	ctx := t.Context()
	db, _ := wf.DB(ctx, root)
	if _, err := wf.SetWorkItemStatus(ctx, root, id, workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{"", "matching", "other"} {
		r := recordCheckout(t, root, wf, id, "done")
		if owner != "matching" {
			if _, err := db.Exec("UPDATE runs SET worktree_json=json_set(worktree_json,'$.ownerRunId',?) WHERE id=?", owner, r.ID); err != nil {
				t.Fatal(err)
			}
		}
		if owner == "other" {
			got, err := SweepTerminalWorktrees(ctx, wf, root, false)
			if err != nil || len(got.Skipped) != 1 || got.Skipped[0].Reason != "owner-mismatch" || got.Skipped[0].Path != r.Worktree.Path {
				t.Fatal(got, err)
			}
		}
		soloGit(t, root, "worktree", "remove", "--force", "--", r.Worktree.Path)
		if err := os.Remove(r.Worktree.WorkspacePath); err != nil {
			t.Fatal(err)
		}
		for _, dry := range []bool{true, false} {
			got, err := SweepTerminalWorktrees(ctx, wf, root, dry)
			if err != nil || len(got.Skipped)+len(got.Candidates) != 0 {
				t.Fatal(got, err)
			}
			stored, err := loadRun(ctx, db, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			clear := !dry && owner != "other"
			if (stored.Worktree.Path == "") != clear || (stored.Worktree.WorkspacePath == "") != clear {
				t.Fatal(owner, dry, stored.Worktree)
			}
		}
	}
}

func TestSweepDoneMergePending(t *testing.T) {
	root, wf, id := cleanupFixture(t)
	ctx := t.Context()
	r := recordCheckout(t, root, wf, id, "merge_pending")
	dir := r.Worktree.Path
	writeSoloFile(t, dir, "change", "unmerged")
	soloGit(t, dir, "add", "change")
	soloGit(t, dir, "commit", "-m", "unmerged")
	head := soloGit(t, dir, "rev-parse", "HEAD")
	cache := filepath.Join(dir, "node_modules")
	if err := os.MkdirAll(cache, 0755); err != nil {
		t.Fatal(err)
	}
	writeSoloFile(t, cache, "dep", "cache")
	if _, err := wf.SetWorkItemStatus(ctx, root, id, workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	db, _ := wf.DB(ctx, root)
	if _, err := db.Exec("UPDATE runs SET updated_at=datetime('now','-2 days') WHERE id=?", r.ID); err != nil {
		t.Fatal(err)
	}
	for _, strip := range []bool{false, true} {
		got, err := SweepAllWorkspaces(ctx, wf, []string{root}, false, strip)
		if err != nil || got.Removed != 0 || (got.StrippedCount == 1) != strip || soloGit(t, dir, "rev-parse", "HEAD") != head {
			t.Fatal(got, err)
		}
		if _, err := os.Stat(cache); (strip && !os.IsNotExist(err)) || (!strip && err != nil) {
			t.Fatal(strip, err)
		}
	}
}

func TestSweepExpiredLiveWorker(t *testing.T) {
	root, wf, id := cleanupFixture(t)
	ctx := t.Context()
	r := recordCheckout(t, root, wf, id, "done")
	db, _ := wf.DB(ctx, root)
	if _, err := db.Exec("UPDATE work_items SET status='cancelled'"); err != nil {
		t.Fatal(err)
	}
	key := "workitem:" + id
	lease, err := AcquireLease(ctx, db, key, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if _, err := db.Exec("UPDATE run_leases SET expires_at='2000-01-01T00:00:00Z'"); err != nil {
		t.Fatal(err)
	}
	got, err := SweepTerminalWorktrees(ctx, wf, root, false)
	if err != nil || len(got.Skipped) != 1 || got.Skipped[0].Reason != "live-worker" || got.Skipped[0].WorkItemID != id {
		t.Fatal(got, err)
	}
	info, err := loadLeaseByKey(ctx, db, key)
	if err != nil || info == nil || info.RunID != r.ID || info.Alive {
		t.Fatal(info, err)
	}
	if _, err := os.Stat(r.Worktree.Path); err != nil {
		t.Fatal(err)
	}
}

func TestSweepMissingCheckoutWithSibling(t *testing.T) {
	root, wf, id := cleanupFixture(t)
	ctx := t.Context()
	r := recordCheckout(t, root, wf, id, "done")
	db, _ := wf.DB(ctx, root)
	if _, err := db.Exec("UPDATE work_items SET status='done'"); err != nil {
		t.Fatal(err)
	}
	writeSoloFile(t, r.Worktree.WorkspacePath, "keep", "sibling")
	soloGit(t, root, "worktree", "remove", r.Worktree.Path)
	if _, err := SweepTerminalWorktrees(ctx, wf, root, false); err != nil {
		t.Fatal(err)
	}
	stored, err := loadRun(ctx, db, r.ID)
	if err != nil || stored.Worktree.Path != "" || stored.Worktree.WorkspacePath != "" {
		t.Fatal(stored, err)
	}
	if _, err := os.Stat(filepath.Join(r.Worktree.WorkspacePath, "keep")); err != nil {
		t.Fatal(err)
	}
}

func TestSweepStripFailure(t *testing.T) {
	root, wf, id := cleanupFixture(t)
	ctx := t.Context()
	r := recordCheckout(t, root, wf, id, "blocked")
	db, _ := wf.DB(ctx, root)
	if _, err := db.Exec("UPDATE runs SET updated_at=datetime('now','-2 days')"); err != nil {
		t.Fatal(err)
	}
	admin := soloGit(t, r.Worktree.Path, "rev-parse", "--absolute-git-dir")
	writeSoloFile(t, admin, "index.lock", "")
	got, err := SweepAllWorkspaces(ctx, wf, []string{root}, false, true)
	if err == nil || !strings.Contains(err.Error(), r.ID) || len(got.Errors) != 1 || got.Errors[0].Code != "strip-failed" {
		t.Fatal(got, err)
	}
}
