package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func assertWorktreeRemoved(t *testing.T, repo string, wt WorktreeHandle) {
	t.Helper()
	mgr := WorktreeManager{}
	clean, err := mgr.Finalize(repo, wt, "done", true, true)
	if err != nil || clean.Preserved || clean.Path != "" || clean.WorkspacePath != "" ||
		clean.CleanupReason != "integrated" || !clean.Integrated || clean.IntegratedCommit != wt.IntegratedCommit {
		t.Fatalf("finalize: %+v, %v", clean, err)
	}
	if _, err := os.Stat(wt.WorkspacePath); !os.IsNotExist(err) {
		t.Fatalf("workspace still exists: %s (%v)", wt.WorkspacePath, err)
	}
	if list := integrationTestGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, filepath.Base(wt.WorkspacePath)) {
		t.Fatalf("worktree still registered: %s", list)
	}
	for _, handle := range []WorktreeHandle{clean, wt} {
		again, err := mgr.Finalize(repo, handle, "done", true, true)
		if err != nil || again.Path != "" || again.Preserved || again.CleanupReason != clean.CleanupReason {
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

func TestFinalizePreservesUnsafeWorktree(t *testing.T) {
	repo := initTestGitRepo(t)
	commitIntegrationTestFile(t, repo, ".gitignore", ".env*\n*.db\nnode_modules/\n.jtao/\n")
	mgr := WorktreeManager{}
	for _, tc := range []struct{ name, reason string }{
		{"unintegrated", "not-integrated"},
		{"integration-error", "not-integrated"},
		{"locked", "worktree-locked"},
		{"index-lock", "git-operation-in-progress"},
		{"rebase", "git-operation-in-progress"},
		{"active-branch", "active-worktree"},
		{"current-checkout", "active-worktree"},
		{"current-directory", "active-worktree"},
		{"staged", "changes-detected"},
		{"dirty", "changes-detected"},
		{"assume-unchanged", "hidden-index-changes"},
		{"skip-worktree", "hidden-index-changes"},
		{"untracked", "changes-detected"},
		{"ignored-env", "ignored-local-files"},
		{"ignored-db", "ignored-local-files"},
		{"ignored-workflow", "ignored-local-files"},
		{"parent-file", "local-workspace-files"},
		{"unique", "unique-commits"},
		{"unique-before-equivalent-tip", "unique-commits"},
		{"replaced", "unowned-worktree"},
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
			case "unintegrated":
				wt.Integrated, wt.IntegratedCommit = false, ""
			case "integration-error":
				wt.IntegrationError = "rejected"
			case "locked":
				integrationTestGit(t, repo, "worktree", "lock", path)
			case "index-lock":
				writeIntegrationTestFile(t, admin, "index.lock", "")
			case "rebase":
				writeIntegrationTestFile(t, admin, "rebase-merge/head-name", "detached HEAD")
			case "active-branch":
				integrationTestGit(t, path, "switch", "-c", "user-branch")
			case "current-checkout":
				root = path
			case "current-directory":
				t.Chdir(path)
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
			case "ignored-env":
				writeIntegrationTestFile(t, path, ".env.local", "settings")
			case "ignored-db":
				writeIntegrationTestFile(t, path, "data/local.db", "local data")
			case "ignored-workflow":
				writeIntegrationTestFile(t, path, ".jtao/workflow/workflow.db", "local work")
			case "parent-file":
				writeIntegrationTestFile(t, wt.WorkspacePath, "notes", "local notes")
			case "unique", "unique-before-equivalent-tip":
				commitIntegrationTestFile(t, path, "private", "unique")
				if tc.name == "unique-before-equivalent-tip" {
					commitIntegrationTestFile(t, path, "tip", "shared")
					commitIntegrationTestFile(t, repo, "tip", "shared")
					wt.IntegratedCommit = integrationTestGit(t, path, "rev-parse", "HEAD")
				}
			case "replaced":
				integrationTestGit(t, repo, "worktree", "remove", path)
				integrationTestGit(t, repo, "worktree", "add", "--detach", path, "HEAD")
			case "different-repo":
				root = initTestGitRepo(t)
			case "primary":
				wt.Path, wt.WorkspacePath = repo, filepath.Dir(repo)
			}
			got, err := mgr.Finalize(root, wt, "done", false, true)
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
	for _, status := range []string{"running", "waiting", "paused", "failed", "blocked", "backoff", "merge_pending", "human-gate", "stopped", "cancelled", "unknown"} {
		got, err := mgr.Finalize(repo, wt, status, false, true)
		if err != nil || !got.Preserved || got.CleanupReason != "status-"+status || got.Path != wt.Path || !IsLinkedWorktree(wt.Path) {
			t.Fatalf("unsafe cleanup for %s: %+v, %v", status, got, err)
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
