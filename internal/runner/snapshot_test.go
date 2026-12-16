package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopedTreeIsolation(t *testing.T) {
	root := initTestGitRepo(t)
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func(ref string) string {
		t.Helper()
		tree, err := ScopedTree(root, ref)
		if err != nil {
			t.Fatal(err)
		}
		return tree
	}
	head := snapshot("HEAD")
	if head != integrationTestGit(t, root, "rev-parse", "HEAD^{tree}") {
		t.Fatal("commit tree mismatch")
	}
	write("README.md", "staged")
	integrationTestGit(t, root, "add", "README.md")
	index := integrationTestGit(t, root, "write-tree")
	write("README.md", "dirty")
	write("prior", "existing")
	base := snapshot("")
	if err := os.MkdirAll(filepath.Join(root, ".jtao"), 0755); err != nil {
		t.Fatal(err)
	}
	write(".jtao/state", "private")
	if snapshot("") != base {
		t.Fatal("runtime affected tree")
	}
	write("new", "reviewed")
	current := snapshot("")
	write("new", "after")
	diff, err := ScopedDiff(root, base, current)
	if err != nil || !strings.Contains(diff, "+reviewed") || strings.Contains(diff, "after") || strings.Contains(diff, "README") || strings.Contains(diff, "prior") {
		t.Fatalf("diff %s: %v", diff, err)
	}
	if snapshot("") == current || snapshot("HEAD") != head || integrationTestGit(t, root, "write-tree") != index {
		t.Fatal("snapshot isolation failed")
	}
}
