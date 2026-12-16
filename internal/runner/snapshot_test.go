package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestScopedTreeRacyIndexAndFallback(t *testing.T) {
	root := initTestGitRepo(t)
	integrationTestGit(t, root, "config", "core.trustctime", "false")
	path := filepath.Join(root, "README.md")
	index := filepath.Join(root, ".git", "index")
	stamp := time.Now().Add(-time.Minute).Truncate(time.Second)
	setTime := func(path string, offset time.Duration) {
		t.Helper()
		ts := stamp.Add(offset)
		if err := os.Chtimes(path, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	setTime(path, 100*time.Millisecond)
	integrationTestGit(t, root, "add", "README.md")
	setTime(index, 800*time.Millisecond)
	copyPath := filepath.Join(t.TempDir(), "index")
	if err := copySnapshotIndex(index, copyPath); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(copyPath); err != nil || !info.ModTime().Equal(stamp) {
		t.Fatalf("index timestamp: %v %v", info, err)
	}
	writeIntegrationTestFile(t, root, "README.md", "edit\n")
	setTime(path, 100*time.Millisecond)
	snapshot := func(wantFallback bool) string {
		t.Helper()
		trace := filepath.Join(t.TempDir(), "trace")
		t.Setenv("GIT_TRACE", trace)
		tree, err := ScopedTree(root, "")
		if err != nil {
			t.Fatal(err)
		}
		log, err := os.ReadFile(trace)
		if err != nil || strings.Contains(string(log), "git read-tree") != wantFallback {
			t.Fatalf("fallback=%v: %s %v", wantFallback, log, err)
		}
		return tree
	}
	live := snapshot(false)
	if got := integrationTestGit(t, root, "show", live+":README.md"); got != "edit" {
		t.Fatalf("missed equal-size edit: %q", got)
	}
	writeIntegrationTestFile(t, root, "README.md", "partial")
	integrationTestGit(t, root, "add", "README.md")
	writeIntegrationTestFile(t, root, "README.md", "edit\n")
	if snapshot(true) != live || integrationTestGit(t, root, "show", ":README.md") != "partial" {
		t.Fatal("partial staging leaked")
	}
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	if snapshot(true) != live {
		t.Fatal("missing index changed snapshot")
	}
}

func TestScopedTreeTrackedSettingsAndEnvironment(t *testing.T) {
	root := initTestGitRepo(t)
	const settings = ".jtao/standards.json"
	commitIntegrationTestFile(t, root, settings, "{}")
	head := integrationTestGit(t, root, "rev-parse", "HEAD^{tree}")
	writeIntegrationTestFile(t, root, ".jtao/runtime", "private")
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_ATTR_SOURCE"} {
		t.Setenv(key, filepath.Join(t.TempDir(), "missing"))
	}
	for _, ref := range []string{"", "HEAD", "HEAD~0"} {
		if got, err := ScopedTree(root, ref); err != nil || got != head {
			t.Fatalf("%q: %s %v", ref, got, err)
		}
	}
	writeIntegrationTestFile(t, root, settings, "changed")
	tree, err := ScopedTree(root, "")
	if err != nil {
		t.Fatal(err)
	}
	diff, err := ScopedDiff(root, head, tree)
	if err != nil || !strings.Contains(diff, "+changed") || strings.Contains(diff, "private") {
		t.Fatalf("%s %v", diff, err)
	}
}

func TestReceiptExecutorTreeDrift(t *testing.T) {
	root := initTestGitRepo(t)
	writeIntegrationTestFile(t, root, ".gitignore", "ignored\n")
	var saved ReceiptRecord
	executor := ReceiptExecutor{Sink: func(_ context.Context, _ string, rec ReceiptRecord) (string, error) {
		saved = rec
		return "receipt:test", nil
	}}
	run := func(script string) ReceiptRecord {
		t.Helper()
		out, err := executor.RunAndRecord(t.Context(), ReceiptExecInput{WorkspaceRoot: root, Command: "sh", Args: []string{"-c", script}})
		if err != nil || out.ReceiptID != "receipt:test" || out.Result.ExitCode != 0 || out.Record.ExecError != saved.ExecError {
			t.Fatalf("%+v %v", out, err)
		}
		return saved
	}
	if rec := run("mkdir -p .jtao && touch .jtao/state ignored"); rec.ExecError != "" || rec.TreeHash == "" {
		t.Fatalf("unexpected drift: %+v", rec)
	}
	for _, script := range []string{"echo edit > README.md", "touch generated"} {
		if rec := run(script); rec.TreeHash != "" || !strings.Contains(rec.ExecError, "tree drift") || rec.FailureKind == "" {
			t.Fatalf("missing drift failure: %+v", rec)
		}
	}
}
