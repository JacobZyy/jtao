package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestForceRemoveRegistrationRefusals(t *testing.T) {
	repo, h := cacheFixture(t, ".env\n")
	guard := func() error { return nil }
	reject := func(root string, candidate WorktreeHandle, want string) {
		t.Helper()
		_, code, err := candidate.ForceRemoveOwned(t.Context(), root, h.InitialHead, guard)
		if code != want {
			t.Fatalf("expected %q got %q (%v)", want, code, err)
		}
		if _, err := os.Stat(h.Path); err != nil {
			t.Fatal(err)
		}
	}
	other := initTestGitRepo(t)
	reject(other, h, "foreign-worktree")
	bad := h
	bad.OwnerRunID = "other"
	reject(repo, bad, "invalid-worktree")
	bad = h
	bad.InitialHead = "different"
	reject(repo, bad, "unowned-worktree")
	reject(h.Path, h, "active-worktree")
	for _, path := range []string{h.Path, h.WorkspacePath, filepath.Join(h.Path, ".git")} {
		if err := os.Rename(path, path+".bak"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path+".bak", path); err != nil {
			t.Fatal(err)
		}
		want := "invalid-worktree"
		if filepath.Base(path) == ".git" {
			want = "not-linked-worktree"
		}
		reject(repo, h, want)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".bak", path); err != nil {
			t.Fatal(err)
		}
	}
	integrationTestGit(t, h.Path, "switch", "-c", "attached")
	reject(repo, h, "active-worktree")
	integrationTestGit(t, h.Path, "switch", "--detach")
	writeIntegrationTestFile(t, h.Path, ".env", "keep")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("REAL_GIT", real)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(`#!/bin/sh
if [ "$1 $2" = "worktree remove" ]; then exit 1; fi
exec "$REAL_GIT" "$@"
`), 0755); err != nil {
		t.Fatal(err)
	}
	reject(repo, h, "remove-failed")
	assertIntegrationTestFile(t, h.Path, ".env", "keep")
	assertIntegrationLockReleased(t, repo)
}
