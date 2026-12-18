package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func assertWorktreeRemoved(t *testing.T, repo string, wt WorktreeHandle) {
	t.Helper()
	assertTerminalWorktreeRemoved(t, repo, wt, WorktreeCleanupOptions{Status: "done"}, "integrated")
}

func assertTerminalWorktreeRemoved(t *testing.T, repo string, wt WorktreeHandle, opts WorktreeCleanupOptions, reason string) {
	t.Helper()
	mgr := WorktreeManager{}
	clean, err := mgr.FinalizeWithOptions(repo, wt, opts)
	if err != nil || clean.Preserved || clean.Path != "" || clean.WorkspacePath != "" ||
		clean.CleanupReason != reason || clean.Integrated != wt.Integrated || clean.IntegratedCommit != wt.IntegratedCommit {
		t.Fatalf("finalize: %+v, %v", clean, err)
	}
	if _, err := os.Stat(wt.WorkspacePath); !os.IsNotExist(err) {
		t.Fatalf("workspace still exists: %s (%v)", wt.WorkspacePath, err)
	}
	if list := integrationTestGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, filepath.Base(wt.WorkspacePath)) {
		t.Fatalf("worktree still registered: %s", list)
	}
	for _, handle := range []WorktreeHandle{clean, wt} {
		again, err := mgr.FinalizeWithOptions(repo, handle, opts)
		if err != nil || again.Path != "" || again.WorkspacePath != "" || again.Preserved || again.CleanupReason != reason {
			t.Fatalf("repeated finalize: %+v, %v", again, err)
		}
	}
	assertIntegrationLockReleased(t, repo)
}

func TestFinalizeIntegratedWorktreeAfterPrimaryRebase(t *testing.T) {
	repo := initTestGitRepo(t)
	commitIntegrationTestFile(t, repo, ".gitignore", "node_modules/\n")
	mgr := WorktreeManager{}
	other, err := mgr.Prepare(repo, "other", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	wt, err := mgr.Prepare(repo, "current", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeIntegrationTestFile(t, wt.Path, "desktop/node_modules/dep/index.js", "dependency")
	commitIntegrationTestFile(t, wt.Path, "first", "one")
	commitIntegrationTestFile(t, wt.Path, "second", "two")
	head := integrationTestGit(t, wt.Path, "rev-parse", "HEAD")
	result, err := FastForwardPrimaryFromWorktree(t.Context(), wt.Path, head, "wi-current")
	if err != nil || result.Status != "integrated" {
		t.Fatalf("integrate: %+v, %v", result, err)
	}
	wt.Integrated, wt.IntegratedCommit, wt.IntegratedBranch = true, result.CommitSHA, result.PrimaryBranch
	// The primary branch was rebased after integration. The source still
	// points at the original two commits.
	commitIntegrationTestFile(t, other.Path, "concurrent", "other change")
	integrationTestGit(t, repo, "rebase", integrationTestGit(t, other.Path, "rev-parse", "HEAD"))
	if integrationTestGit(t, repo, "rev-parse", "HEAD") == head {
		t.Fatal("expected rewritten primary history")
	}
	assertWorktreeRemoved(t, repo, wt)
	assertIntegrationTestFile(t, repo, "first", "one")
	assertIntegrationTestFile(t, repo, "second", "two")
	assertIntegrationTestFile(t, other.Path, "concurrent", "other change")
}

func TestFinalizeIntegratedWorktreeWithIgnoredCaches(t *testing.T) {
	repo := initTestGitRepo(t)
	commitIntegrationTestFile(t, repo, ".gitignore", ".umi-test/\n.umi-production/\n.astro/\n.generated/\n__pycache__/\n.nlab/\ndist/*\n.pytest_cache/\n.jtao/\n")
	wt, err := (WorktreeManager{}).Prepare(repo, "caches", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	wt.Integrated, wt.IntegratedCommit = true, wt.InitialHead
	for _, path := range []string{
		"src/.umi-test/a", "src/.umi-production/b", ".astro/types.d.ts", ".generated/schema.json", "pkg/__pycache__/mod.pyc",
		"web/.nlab/cache/index", "dist/index.js", ".pytest_cache/v/cache/nodeids", ".jtao/runtime.txt",
	} {
		writeIntegrationTestFile(t, wt.Path, path, "generated")
	}
	assertWorktreeRemoved(t, repo, wt)
}

func TestFinalizeBranchRelease(t *testing.T) {
	repo := initTestGitRepo(t)
	commitIntegrationTestFile(t, repo, ".gitignore", "dist/\n")
	wt, err := (WorktreeManager{}).Prepare(repo, "release", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	writeIntegrationTestFile(t, wt.Path, "delivery.txt", "verified")
	branch, err := CommitWorktreeRelease(wt, "wi-release", "Deliver changes")
	if err != nil {
		t.Fatal(err)
	}
	head := integrationTestGit(t, wt.Path, "rev-parse", "HEAD")
	writeIntegrationTestFile(t, wt.Path, "dist/index.js", "build output")
	opts := WorktreeCleanupOptions{Status: "done", DeliveryState: "ready_for_release", DeliveryRef: branch}
	assertTerminalWorktreeRemoved(t, repo, wt.preserve("not-integrated"), opts, "branch-released")
	if tip := integrationTestGit(t, repo, "rev-parse", "--verify", "refs/heads/"+branch); tip != head || tip == wt.InitialHead {
		t.Fatalf("release branch points at %s, want %s", tip, head)
	}
	if primary := integrationTestGit(t, repo, "rev-parse", "HEAD"); primary != wt.InitialHead {
		t.Fatalf("primary moved to %s", primary)
	}
}

func TestFinalizeBranchReleaseRequiresMatchingCleanCheckout(t *testing.T) {
	repo := initTestGitRepo(t)
	commitIntegrationTestFile(t, repo, ".gitignore", ".jtao/workflow/*.db*\n")
	mgr := WorktreeManager{}
	for _, tc := range []struct{ name, reason string }{
		{"running", "status-running"},
		{"not-ready", "not-integrated"},
		{"missing-ref", "not-integrated"},
		{"different-branch", "active-worktree"},
		{"different-tip", "delivery-ref-mismatch"},
		{"detached", "active-worktree"},
		{"dirty", "changes-detected"},
		{"untracked", "changes-detected"},
		{"hidden", "hidden-index-changes"},
		{"workflow", "ignored-local-files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wt, err := mgr.Prepare(repo, tc.name, "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			branch := "release/" + tc.name
			integrationTestGit(t, wt.Path, "switch", "-c", branch)
			opts := WorktreeCleanupOptions{Status: "done", DeliveryState: "ready_for_release", DeliveryRef: branch}
			switch tc.name {
			case "running":
				opts.Status = "running"
			case "not-ready":
				opts.DeliveryState = ""
			case "missing-ref":
				opts.DeliveryRef = ""
			case "different-branch":
				integrationTestGit(t, wt.Path, "switch", "-c", "another-at-same-tip")
			case "different-tip":
				integrationTestGit(t, wt.Path, "switch", "--detach")
				commitIntegrationTestFile(t, wt.Path, "extra", "not on the release branch")
			case "detached":
				integrationTestGit(t, wt.Path, "switch", "--detach")
			case "dirty":
				writeIntegrationTestFile(t, wt.Path, "README.md", "local edits")
			case "untracked":
				writeIntegrationTestFile(t, wt.Path, "notes", "untracked")
			case "hidden":
				integrationTestGit(t, wt.Path, "update-index", "--skip-worktree", "README.md")
				writeIntegrationTestFile(t, wt.Path, "README.md", "hidden edits")
			case "workflow":
				writeIntegrationTestFile(t, wt.Path, ".jtao/workflow/workflow.db-shm", "workflow state")
			}
			got, err := mgr.FinalizeWithOptions(repo, wt, opts)
			if err != nil || !got.Preserved || got.CleanupReason != tc.reason || got.Path != wt.Path || !IsLinkedWorktree(wt.Path) {
				t.Fatalf("want preserved %s, got %+v, %v", tc.reason, got, err)
			}
			assertIntegrationLockReleased(t, repo)
		})
	}
}

func TestFinalizeTerminalDiscard(t *testing.T) {
	for _, status := range []string{"cancelled", "archived"} {
		t.Run(status, func(t *testing.T) {
			repo := initTestGitRepo(t)
			wt, err := (WorktreeManager{}).Prepare(repo, status, "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			commitIntegrationTestFile(t, wt.Path, "abandoned", "not integrated")
			writeIntegrationTestFile(t, wt.Path, "README.md", "unfinished edits")
			writeIntegrationTestFile(t, wt.Path, "untracked", "draft")
			writeIntegrationTestFile(t, wt.WorkspacePath, "scratch/log", "run output")
			// Only prune can clear this separate stale Git registration.
			stale := addIntegrationTestWorktree(t, repo)
			admin := integrationTestGit(t, stale, "rev-parse", "--absolute-git-dir")
			if err := os.RemoveAll(stale); err != nil {
				t.Fatal(err)
			}
			opts := WorktreeCleanupOptions{Status: status, Discard: true}
			assertTerminalWorktreeRemoved(t, repo, wt.preserve("status-stopped"), opts, status)
			if _, err := os.Stat(admin); !os.IsNotExist(err) {
				t.Fatalf("stale registration not pruned: %v", err)
			}
			assertIntegrationTestFile(t, repo, "README.md", "init\n")
		})
	}
}

func TestFinalizeRequiresIdleOwnedWorktree(t *testing.T) {
	repo := initTestGitRepo(t)
	mgr := WorktreeManager{}
	for _, tc := range []struct{ name, reason string }{
		{"locked", "worktree-locked"},
		{"index.lock", "git-operation-in-progress"},
		{"HEAD.lock", "git-operation-in-progress"},
		{"rebase", "git-operation-in-progress"},
		{"current-checkout", "active-worktree"},
		{"current-directory", "active-worktree"},
		{"not-linked", "not-linked-worktree"},
		{"replaced", "unowned-worktree"},
		{"stale-registration", "unowned-worktree"},
		{"wrong-prefix", "unowned-worktree"},
		{"different-repo", "foreign-worktree"},
		{"primary", "unowned-worktree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wt, err := mgr.Prepare(repo, tc.name, "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			wt.Integrated, wt.IntegratedCommit = true, wt.InitialHead
			path, root := wt.Path, repo
			admin := integrationTestGit(t, path, "rev-parse", "--absolute-git-dir")
			switch tc.name {
			case "locked":
				integrationTestGit(t, repo, "worktree", "lock", path)
			case "index.lock", "HEAD.lock":
				writeIntegrationTestFile(t, admin, tc.name, "")
			case "rebase":
				writeIntegrationTestFile(t, admin, "rebase-merge/head-name", "detached HEAD")
			case "current-checkout":
				root = path
			case "current-directory":
				t.Chdir(path)
			case "not-linked":
				wt.Path = filepath.Join(wt.WorkspacePath, "other")
				writeIntegrationTestFile(t, wt.Path, "notes", "not a worktree")
			case "replaced":
				integrationTestGit(t, repo, "worktree", "remove", path)
				integrationTestGit(t, repo, "worktree", "add", "--detach", path, "HEAD")
			case "stale-registration":
				// The checkout points at our marker, but Git associates the
				// registration with a different checkout.
				writeIntegrationTestFile(t, admin, "gitdir", filepath.Join(t.TempDir(), ".git")+"\n")
			case "wrong-prefix":
				wt.OwnerRunID = "another-run"
				if err := os.Mkdir(wt.ownerMarker(admin), 0o700); err != nil {
					t.Fatal(err)
				}
			case "different-repo":
				root = initTestGitRepo(t)
			case "primary":
				wt.Path, wt.WorkspacePath = repo, filepath.Dir(repo)
			}
			for _, opts := range []WorktreeCleanupOptions{
				{Status: "done"},
				{Status: "cancelled", Discard: true},
				{Status: "archived", Discard: true},
			} {
				got, err := mgr.FinalizeWithOptions(root, wt, opts)
				if err != nil || !got.Preserved || got.CleanupReason != tc.reason || got.Path != wt.Path || got.WorkspacePath != wt.WorkspacePath {
					t.Fatalf("%s: want preserved %s, got %+v, %v", opts.Status, tc.reason, got, err)
				}
				if !IsLinkedWorktree(path) {
					t.Fatal("worktree lost")
				}
				assertIntegrationTestFile(t, repo, "README.md", "init\n")
				assertIntegrationLockReleased(t, repo)
			}
		})
	}
}

func TestFinalizeDiscardProtectsPrimaryFromAnotherCheckout(t *testing.T) {
	repo := initTestGitRepo(t)
	mgr := WorktreeManager{}
	wt, err := mgr.Prepare(repo, "primary", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	// The caller is outside the workspace, but removing the whole parent
	// would also delete the primary checkout that has since moved there.
	primary := filepath.Join(wt.WorkspacePath, "primary")
	if err := os.Rename(repo, primary); err != nil {
		t.Fatal(err)
	}
	integrationTestGit(t, primary, "worktree", "repair", wt.Path)
	other := addIntegrationTestWorktree(t, primary)
	got, err := mgr.FinalizeWithOptions(other, wt, WorktreeCleanupOptions{Status: "archived", Discard: true})
	if err != nil || !got.Preserved || got.CleanupReason != "active-worktree" || !IsLinkedWorktree(wt.Path) {
		t.Fatalf("unsafe discard beside primary: %+v, %v", got, err)
	}
	assertIntegrationTestFile(t, primary, "README.md", "init\n")
	assertIntegrationLockReleased(t, primary)
}

func TestFinalizeProtectsTrackedWorkflowDatabase(t *testing.T) {
	repo := initTestGitRepo(t)
	commitIntegrationTestFile(t, repo, ".jtao/workflow/workflow.db", "workflow state")
	if reason, err := checkWorktreeFiles(repo); err != nil || reason != "workflow-database" {
		t.Fatalf("tracked workflow database should block removal: %q, %v", reason, err)
	}
}

func TestFinalizePreservesUnsafeWorktree(t *testing.T) {
	repo := initTestGitRepo(t)
	commitIntegrationTestFile(t, repo, ".gitignore", ".env*\n*.db\nnode_modules/\n.jtao/\n")
	mgr := WorktreeManager{}
	for _, tc := range []struct{ name, reason string }{
		{"unintegrated", "not-integrated"},
		{"integration-error", "not-integrated"},
		{"active-branch", "active-worktree"},
		{"staged", "changes-detected"},
		{"dirty", "changes-detected"},
		{"assume-unchanged", "hidden-index-changes"},
		{"skip-worktree", "hidden-index-changes"},
		{"untracked", "changes-detected"},
		{"unignored-cache", "changes-detected"},
		{"ignored-env", "ignored-local-files"},
		{"ignored-db", "ignored-local-files"},
		{"ignored-workflow", "ignored-local-files"},
		{"ignored-workflow-wal", "ignored-local-files"},
		{"parent-file", "local-workspace-files"},
		{"unique", "unique-commits"},
		{"unique-before-equivalent-tip", "unique-commits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wt, err := mgr.Prepare(repo, tc.name, "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			wt.Integrated, wt.IntegratedCommit = true, wt.InitialHead
			path := wt.Path
			switch tc.name {
			case "unintegrated":
				wt.Integrated, wt.IntegratedCommit = false, ""
			case "integration-error":
				wt.IntegrationError = "rejected"
			case "active-branch":
				integrationTestGit(t, path, "switch", "-c", "user-branch")
			case "staged":
				writeIntegrationTestFile(t, path, ".jtao/config", "user settings")
				integrationTestGit(t, path, "add", "-f", ".jtao/config")
			case "dirty":
				writeIntegrationTestFile(t, path, "README.md", "user edits")
			case "assume-unchanged", "skip-worktree":
				integrationTestGit(t, path, "update-index", "--"+tc.name, "README.md")
				writeIntegrationTestFile(t, path, "README.md", "hidden user edits")
			case "untracked":
				integrationTestGit(t, repo, "config", "status.showUntrackedFiles", "no")
				writeIntegrationTestFile(t, path, "draft\nfile", "notes")
			case "unignored-cache":
				writeIntegrationTestFile(t, path, "dist/handwritten.js", "user work")
			case "ignored-env":
				writeIntegrationTestFile(t, path, ".env.local", "settings")
			case "ignored-db":
				writeIntegrationTestFile(t, path, "data/local.db", "local data")
			case "ignored-workflow":
				writeIntegrationTestFile(t, path, ".jtao/workflow/workflow.db", "local work")
			case "ignored-workflow-wal":
				writeIntegrationTestFile(t, path, ".jtao/workflow/workflow.db-wal", "local work")
			case "parent-file":
				writeIntegrationTestFile(t, wt.WorkspacePath, "notes", "local notes")
			case "unique", "unique-before-equivalent-tip":
				commitIntegrationTestFile(t, path, "private", "unique")
				if tc.name == "unique-before-equivalent-tip" {
					commitIntegrationTestFile(t, path, "tip", "shared")
					commitIntegrationTestFile(t, repo, "tip", "shared")
					wt.IntegratedCommit = integrationTestGit(t, path, "rev-parse", "HEAD")
				}
			}
			got, err := mgr.Finalize(repo, wt, "done", false, true)
			if err != nil || !got.Preserved || got.CleanupReason != tc.reason || got.Path != wt.Path || got.WorkspacePath != wt.WorkspacePath {
				t.Fatalf("want preserved %s, got %+v, %v", tc.reason, got, err)
			}
			if !IsLinkedWorktree(path) {
				t.Fatal("worktree lost")
			}
			assertIntegrationTestFile(t, repo, "README.md", "init\n")
			assertIntegrationLockReleased(t, repo)
		})
	}
}

func TestFinalizeRequiresCompletedRun(t *testing.T) {
	repo := initTestGitRepo(t)
	mgr := WorktreeManager{}
	wt, err := mgr.Prepare(repo, "status", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	wt.Integrated = true
	for _, status := range []string{"running", "waiting", "paused", "failed", "blocked", "backoff", "merge_pending", "human-gate", "stopped", "cancelled", "archived", "unknown"} {
		got, err := mgr.Finalize(repo, wt, status, false, true)
		if err != nil || !got.Preserved || got.CleanupReason != "status-"+status || got.Path != wt.Path || !IsLinkedWorktree(wt.Path) {
			t.Fatalf("unsafe cleanup for %s: %+v, %v", status, got, err)
		}
	}
	for _, status := range []string{"running", "paused", "failed", "blocked", "stopped", "done", ""} {
		got, err := mgr.FinalizeWithOptions(repo, wt, WorktreeCleanupOptions{Status: status, Discard: true})
		if err != nil || !got.Preserved || got.CleanupReason != "status-"+status || !IsLinkedWorktree(wt.Path) {
			t.Fatalf("unsafe discard for %s: %+v, %v", status, got, err)
		}
	}
	release, err := acquireIntegrationLock(t.Context(), filepath.Join(repo, ".git", DefaultIntegrationLockName), "other", repo, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := mgr.Finalize(repo, wt, "done", true, true)
	if err != nil || !got.Preserved || got.CleanupReason != "integration-locked" || !IsLinkedWorktree(wt.Path) {
		t.Fatalf("unsafe cleanup during integration: %+v, %v", got, err)
	}
	discard, err := mgr.FinalizeWithOptions(repo, wt, WorktreeCleanupOptions{Status: "cancelled", Discard: true})
	if err != nil || !discard.Preserved || discard.CleanupReason != "integration-locked" || !IsLinkedWorktree(wt.Path) {
		t.Fatalf("unsafe discard during integration: %+v, %v", discard, err)
	}
	release()
	assertWorktreeRemoved(t, repo, got)
}

func TestFinalizePreservesCheckoutWhenGitRefusesRemoval(t *testing.T) {
	repo, module := initTestGitRepo(t), initTestGitRepo(t)
	integrationTestGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", module, "dep")
	integrationTestGit(t, repo, "commit", "-m", "add submodule")
	mgr := WorktreeManager{}
	wt, err := mgr.Prepare(repo, "submodule", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	// Git refuses unforced removal of a checkout with a populated submodule.
	integrationTestGit(t, wt.Path, "-c", "protocol.file.allow=always", "submodule", "update", "--init")
	wt.Integrated = true
	got, err := mgr.Finalize(repo, wt, "done", true, true)
	if err == nil || !got.Preserved || got.CleanupReason != "remove-failed" || got.Path != wt.Path || got.WorkspacePath != wt.WorkspacePath {
		t.Fatalf("lost metadata after Git refused removal: %+v, %v", got, err)
	}
	assertIntegrationTestFile(t, wt.Path, "dep/README.md", "init\n")
	assertIntegrationLockReleased(t, repo)
}

func TestEmptyWorkflowReceipts(t *testing.T) {
	dir := t.TempDir()
	receipts := filepath.Join(dir, ".jtao", "workflow", "receipts")
	if err := os.MkdirAll(receipts, 0755); err != nil {
		t.Fatal(err)
	}
	writeIntegrationTestFile(t, dir, ".jtao/workflow/workflow.db", "")
	if !emptyWorkflow(dir) {
		t.Fatal("empty receipts should be safe")
	}
	writeIntegrationTestFile(t, receipts, "saved.json", "{}")
	if emptyWorkflow(dir) {
		t.Fatal("must preserve saved receipts")
	}
}

func TestIntegrationAfterBranchSwitch(t *testing.T) {
	repo := initTestGitRepo(t)
	wt, err := (WorktreeManager{}).Prepare(repo, "switch", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	commitIntegrationTestFile(t, wt.Path, "change", "unique")
	head := integrationTestGit(t, wt.Path, "rev-parse", "HEAD")
	wt.Integrated, wt.IntegratedCommit, wt.IntegratedBranch = true, head, "previous"
	if reason, err := wt.checkIntegration(repo, head); err != nil || reason != "primary-branch-changed" {
		t.Fatal(reason, err)
	}
	integrationTestGit(t, repo, "branch", "previous", head)
	if reason, err := wt.checkIntegration(repo, head); err != nil || reason != "" {
		t.Fatal(reason, err)
	}
	integrationTestGit(t, repo, "switch", "-c", "current", head)
	integrationTestGit(t, repo, "branch", "-d", "previous")
	assertWorktreeRemoved(t, repo, wt)
}

func TestPrepareRollsBackFailedCheckoutHook(t *testing.T) {
	repo := initTestGitRepo(t)
	base := t.TempDir()
	t.Setenv("JTAO_WORKTREE_ROOT", base)
	hooks := t.TempDir()
	integrationTestGit(t, repo, "config", "core.hooksPath", hooks)
	if err := os.WriteFile(filepath.Join(hooks, "post-checkout"), []byte("#!/bin/sh\necho hook-failed >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	before := integrationTestGit(t, repo, "worktree", "list", "--porcelain")
	if _, err := (WorktreeManager{}).Prepare(repo, "hook", "HEAD"); err == nil || !strings.Contains(err.Error(), "hook-failed") {
		t.Fatalf("expected hook error, got %v", err)
	}
	if entries, err := os.ReadDir(base); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	if after := integrationTestGit(t, repo, "worktree", "list", "--porcelain"); after != before {
		t.Fatal(after)
	}
}
