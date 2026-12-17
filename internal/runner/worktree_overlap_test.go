package runner

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

func TestInspectPreviewConflict(t *testing.T) {
	primary := initTestGitRepo(t)
	path := filepath.Join(t.TempDir(), "solo")
	integrationTestGit(t, primary, "worktree", "add", "--detach", path)
	commitIntegrationTestFile(t, path, "README.md", "solo\n")
	commitIntegrationTestFile(t, primary, "README.md", "primary\n")
	writeIntegrationTestFile(t, path, "untracked file", "new")
	before := integrationTestGit(t, path, "status", "--porcelain")
	got := inspectPreview(context.Background(), primary, path)
	if got.Merge == nil || got.Merge.Status != "conflict" || !slices.Equal(got.Merge.ConflictFiles, []string{"README.md"}) || !slices.Equal(got.Files, []string{"README.md", "untracked file"}) {
		t.Fatalf("preview %+v files %v", got.Merge, got.Files)
	}
	if before != integrationTestGit(t, path, "status", "--porcelain") || got.Merge.SourceHead != integrationTestGit(t, path, "rev-parse", "HEAD") {
		t.Fatal("preview modified worktree")
	}
	if got := inspectPreview(context.Background(), primary, initTestGitRepo(t)); got.Merge != nil || len(got.Files) > 0 {
		t.Fatal("cross-repository preview")
	}
}
