package scheduler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestForceRemoveGuards(t *testing.T) {
	ctx := t.Context()
	root, wf, id := cleanupFixture(t)
	r := recordCheckout(t, root, wf, id, "done")
	h := r.Worktree
	db, _ := wf.DB(ctx, root)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	q := ForceRemoveRequest{WorkspacePath: root, WorkItemID: id, RunID: r.ID, Path: h.Path, ExpectedHead: h.InitialHead, Confirm: true}
	refuse := func(req ForceRemoveRequest) {
		t.Helper()
		if _, err := ForceRemoveWorktree(ctx, wf, []string{root}, req); err == nil {
			t.Fatalf("accepted %+v", req)
		}
		if _, err := os.Stat(h.Path); err != nil {
			t.Fatal(err)
		}
		stored, err := loadRun(ctx, db, r.ID)
		if err != nil || stored.Worktree.Path != h.Path {
			t.Fatal(stored, err)
		}
	}
	refuse(q)
	exec("UPDATE work_items SET status='done'")
	for _, change := range []func(*ForceRemoveRequest){
		func(v *ForceRemoveRequest) { v.Confirm = false }, func(v *ForceRemoveRequest) { v.WorkspacePath = t.TempDir() }, func(v *ForceRemoveRequest) { v.WorkItemID += "x" },
		func(v *ForceRemoveRequest) { v.RunID += "x" }, func(v *ForceRemoveRequest) { v.NodeID = "edit" }, func(v *ForceRemoveRequest) { v.Path = root }, func(v *ForceRemoveRequest) { v.ExpectedHead = "" }, func(v *ForceRemoveRequest) { v.ExpectedHead = "HEAD" },
	} {
		bad := q
		change(&bad)
		refuse(bad)
	}
	lease, err := AcquireLease(ctx, db, "workitem:"+id, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	refuse(q)
	exec("UPDATE run_leases SET expires_at='2000-01-01T00:00:00Z'")
	refuse(q)
	lease.Release()
	for _, status := range []string{"running", "blocked", "failed", "stopped", "merge_pending"} {
		exec("UPDATE runs SET status=?", status)
		refuse(q)
	}
	exec("UPDATE runs SET status='done'")
	exec("INSERT INTO run_turns(id,run_id,work_item_id,node_id,iteration,phase_state,started_at) VALUES('t',?,?,'edit',1,'started','')", r.ID, id)
	refuse(q)
	exec("UPDATE run_turns SET phase_state='completed'")
	exec("UPDATE runs SET worktree_json=json_set(worktree_json,'$.ownerRunId','wrong')")
	refuse(q)
	exec("UPDATE runs SET worktree_json=json_set(worktree_json,'$.ownerRunId',?)", r.ID)
	exec("CREATE TRIGGER reject_update BEFORE UPDATE ON runs BEGIN SELECT RAISE(IGNORE); END")
	refuse(q)
	exec("DROP TRIGGER reject_update")
	admin := soloGit(t, h.Path, "rev-parse", "--absolute-git-dir")
	for _, file := range []string{"locked", "index.lock", "MERGE_HEAD", "rebase-merge", "HEAD.lock"} {
		writeSoloFile(t, admin, file, "")
		refuse(q)
		if err := os.Remove(filepath.Join(admin, file)); err != nil {
			t.Fatal(err)
		}
	}
	markers, _ := filepath.Glob(filepath.Join(admin, "jtao-owner-*"))
	if len(markers) != 1 {
		t.Fatal(markers)
	}
	for _, p := range []string{markers[0], filepath.Join(admin, "gitdir"), filepath.Join(h.Path, ".git")} {
		if err := os.Rename(p, p+".bak"); err != nil {
			t.Fatal(err)
		}
		if filepath.Base(p) == "gitdir" {
			writeSoloFile(t, admin, "gitdir", filepath.Join(root, ".git"))
		}
		refuse(q)
		if err := os.Rename(p+".bak", p); err != nil {
			t.Fatal(err)
		}
	}
	lock := filepath.Join(root, ".git", runner.DefaultIntegrationLockName)
	if err := os.Mkdir(lock, 0700); err != nil {
		t.Fatal(err)
	}
	refuse(q)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	writeSoloFile(t, h.Path, "dirty", "draft")
	writeSoloFile(t, h.WorkspacePath, "keep", "sibling")
	result, err := ForceRemoveWorktree(ctx, wf, []string{root}, q)
	if err != nil || result.Removed != 1 || result.Path != h.Path || result.FreedBytes <= 0 {
		t.Fatal(result, err)
	}
	if _, err := os.Stat(h.Path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(h.WorkspacePath, "keep")); err != nil {
		t.Fatal(err)
	}
	stored, err := loadRun(ctx, db, r.ID)
	if err != nil || stored.Worktree.Path != "" || stored.Worktree.WorkspacePath != "" || stored.Worktree.InitialHead != h.InitialHead {
		t.Fatal(stored, err)
	}
	if _, err := ForceRemoveWorktree(ctx, wf, []string{root}, q); err == nil {
		t.Fatal("replayed")
	}
}

func TestForceRemoveTeam(t *testing.T) {
	ctx := t.Context()
	root, wf, id := cleanupFixture(t)
	db, _ := wf.DB(ctx, root)
	if _, err := wf.SetWorkItemStatus(ctx, root, id, workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	if err := insertRun(ctx, db, RunRecord{ID: "team", WorkItemID: id, Mode: "team", Status: "done"}); err != nil {
		t.Fatal(err)
	}
	for _, node := range []string{"a", "b"} {
		h, err := (runner.WorktreeManager{}).Prepare(root, "team-"+node, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		if err := saveTeamWorktree(ctx, db, "team", node, &h); err != nil {
			t.Fatal(err)
		}
	}
	load := func() map[string]runner.WorktreeHandle {
		var raw string
		var nodes map[string]runner.WorktreeHandle
		if err := db.QueryRow("SELECT worktree_json FROM runs").Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(raw), &nodes); err != nil {
			t.Fatal(err)
		}
		return nodes
	}
	before := load()
	a := before["a"]
	q := ForceRemoveRequest{WorkspacePath: root, WorkItemID: id, RunID: "team", Path: a.Path, ExpectedHead: a.InitialHead, Confirm: true}
	for _, node := range []string{"", "b", "unknown", "a"} {
		q.NodeID = node
		_, err := ForceRemoveWorktree(ctx, wf, []string{root}, q)
		if (node == "a") != (err == nil) {
			t.Fatal(node, err)
		}
	}
	after := load()
	if after["a"].Path != "" || after["b"].Path != before["b"].Path {
		t.Fatal(after)
	}
	if _, err := os.Stat(a.WorkspacePath); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := os.Stat(before["b"].Path); err != nil {
		t.Fatal(err)
	}
}

func TestSweepDiagnosticPayload(t *testing.T) {
	root, wf, id := cleanupFixture(t)
	ctx := t.Context()
	r := recordCheckout(t, root, wf, id, "done")
	db, _ := wf.DB(ctx, root)
	r.Worktree.Integrated = true
	r.Worktree.IntegratedBranch = "main"
	r.Worktree.IntegratedCommit = r.Worktree.InitialHead
	if err := updateRun(ctx, db, r); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, root, id, workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	writeSoloFile(t, r.Worktree.Path, ".env.local", "secret")
	missing := t.TempDir()
	broken := t.TempDir()
	writeSoloFile(t, broken, ".jtao", "not a directory")
	got, err := SweepAllWorkspaces(ctx, wf, []string{root, missing, broken}, false, false)
	if err == nil || len(got.Errors) != 1 || got.Errors[0].WorkspacePath != broken || len(got.Skipped) != 2 || got.Skipped[1].Reason != "no-workflow-database" {
		t.Fatal(got, err)
	}
	item := got.Skipped[0]
	raw, _ := json.Marshal(got)
	if item.WorkspacePath != root || item.WorkItemTitle != "cleanup" || item.WorkItemID != id || item.RunID != r.ID || item.Head != r.Worktree.InitialHead || item.PrimaryBranch != "main" || item.IntegratedBranch != "main" || item.IntegratedCommit != item.Head || item.Bytes <= 0 || !item.CanForceRemove || item.Reason != "ignored-local-files" || len(item.IgnoredFiles) != 1 || item.IgnoredFiles[0] != ".env.local" || strings.Contains(string(raw), "secret") {
		t.Fatal(string(raw))
	}
}

func TestForceRemoveDiscardedRun(t *testing.T) {
	for _, tc := range []struct{ status, archived string }{{"done", "2026-01-01T00:00:00Z"}, {"cancelled", ""}} {
		t.Run(tc.status, func(t *testing.T) {
			ctx := t.Context()
			root, wf, id := cleanupFixture(t)
			r := recordCheckout(t, root, wf, id, "blocked")
			db, _ := wf.DB(ctx, root)
			if _, err := db.Exec("UPDATE work_items SET status=?, archived_at=? WHERE id=?", tc.status, tc.archived, id); err != nil {
				t.Fatal(err)
			}
			q := ForceRemoveRequest{WorkspacePath: root, WorkItemID: id, RunID: r.ID, Path: r.Worktree.Path, ExpectedHead: r.Worktree.InitialHead, Confirm: true}
			if got, err := ForceRemoveWorktree(ctx, wf, []string{root}, q); err != nil || got.Removed != 1 {
				t.Fatal(got, err)
			}
		})
	}
}
