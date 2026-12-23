package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

// Simulate a crash between removing a checkout and persisting its cleared path.
func TestWorktreePruneCommandAndUIStartup(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", "")
	t.Setenv("JTAO_REGISTRY_PATH", filepath.Join(t.TempDir(), "registry.json"))
	wf := workflow.NewService()
	defer wf.Close()
	ctx := t.Context()
	fixture := func() string {
		root := t.TempDir()
		if err := exec.Command("git", "init", root).Run(); err != nil {
			t.Fatal(err)
		}
		item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: root, Title: "orphan"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := wf.SetWorkItemStatus(ctx, root, item.ID, workflow.WorkCancelled, true); err != nil {
			t.Fatal(err)
		}
		parent := filepath.Join(root, "jtao-wt-orphan-gone")
		data, err := json.Marshal(runner.WorktreeHandle{Enabled: true, OwnerRunID: "orphan", Path: filepath.Join(parent, "repo"), WorkspacePath: parent, InitialHead: "initial"})
		if err != nil {
			t.Fatal(err)
		}
		db, err := wf.DB(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO runs(id,work_item_id,mode,worktree_json,created_at,updated_at) VALUES('orphan',?,'solo',?,'','')`, item.ID, string(data)); err != nil {
			t.Fatal(err)
		}
		if err := workflow.RegisterWorkspace(root); err != nil {
			t.Fatal(err)
		}
		return root
	}
	root := fixture()
	for _, dry := range []bool{true, false} {
		cmd := NewRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		args := []string{"work", "prune-worktrees", "--workspace", root, "--json"}
		if dry {
			args = append(args, "--dry-run")
		}
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		var result scheduler.WorktreeSweepResult
		if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.DryRun != dry || len(result.Candidates) != 0 || len(result.Skipped) != 0 || result.Removed != 0 {
			t.Fatalf("prune: %s %v", out.String(), err)
		}
		run, err := scheduler.LatestRun(ctx, wf, root, "orphan", "")
		if err != nil || run == nil || run.Worktree == nil {
			t.Fatalf("load orphan after prune: %v, %v", run, err)
		}
		var parent, path string
		if dry {
			parent = filepath.Join(root, "jtao-wt-orphan-gone")
			path = filepath.Join(parent, "repo")
		}
		if run.Worktree.Path != path || run.Worktree.WorkspacePath != parent {
			t.Fatalf("dry-run=%t: unexpected stored paths: %+v", dry, run.Worktree)
		}
	}
	roots := []string{fixture(), fixture()}
	ui, cancel := context.WithCancel(ctx)
	cmd := NewRootCmd()
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{"ui", "--no-open", "--addr", "127.0.0.1:0", "--workspace", root})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ui) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for _, ws := range roots {
		deadline := time.Now().Add(5 * time.Second)
		for {
			r, err := scheduler.LatestRun(ctx, wf, ws, "orphan", "")
			if err != nil {
				t.Fatal(err)
			}
			if r != nil && r.Worktree != nil && r.Worktree.Path == "" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("startup skipped %s", ws)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func TestDiskHealthCommands(t *testing.T) {
	root := t.TempDir()
	t.Setenv("JTAO_REGISTRY_PATH", filepath.Join(root, "registry.json"))
	for _, args := range [][]string{{"disk-health"}, {"prune-worktrees", "--strip-stale", "--dry-run"}} {
		cmd := NewRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs(append(append([]string{"work"}, args...), "--workspace", root, "--json", "--all-workspaces"))
		if err := cmd.Execute(); err != nil || !json.Valid(out.Bytes()) {
			t.Fatal(err, out.String())
		}
	}
}

func TestPruneStructuredOutput(t *testing.T) {
	root := t.TempDir()
	t.Setenv("JTAO_STATE_DIR", "")
	t.Setenv("JTAO_REGISTRY_PATH", filepath.Join(t.TempDir(), "registry.json"))
	for _, asJSON := range []bool{false, true} {
		cmd := NewRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		args := []string{"work", "prune-worktrees", "--workspace", root}
		if asJSON {
			args = append(args, "--json")
		}
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		if asJSON {
			var got scheduler.WorktreeSweepResult
			if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Errors == nil || len(got.Skipped) != 1 || got.Skipped[0].Reason != "no-workflow-database" || got.Skipped[0].WorkspacePath != root {
				t.Fatal(out.String(), err)
			}
		} else if !bytes.Contains(out.Bytes(), []byte("skipped "+root+" (no-workflow-database)")) {
			t.Fatal(out.String())
		}
	}
	got := formatWorktreeSweep(scheduler.WorktreeSweepResult{Errors: []scheduler.WorktreeSweepError{{WorkspacePath: root, Code: "sweep-failed", Detail: "failed"}}})
	if !bytes.Contains([]byte(got), []byte("error "+root+" (sweep-failed) failed")) {
		t.Fatal(got)
	}
}
