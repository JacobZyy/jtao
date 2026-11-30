package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmds := [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Test User"},
		{"config", "user.email", "test@example.com"},
	}
	for _, args := range cmds {
		if _, err := runGit(dir, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(dir, "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(dir, "commit", "-m", "chore: init"); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestParseCodexEnvironmentSetupScriptAndResolution(t *testing.T) {
	tomlLiteral := `# Generated
version = 1
name = "demo"

[setup]
script = '''
set -eu
echo "hello" > .setup-marker
'''

[other]
script = "ignored"
`
	got, ok, err := ParseCodexEnvironmentSetupScript(tomlLiteral)
	if err != nil || !ok {
		t.Fatalf("expected literal script parsed, ok=%v err=%v", ok, err)
	}
	if !strings.Contains(got, `echo "hello" > .setup-marker`) || strings.Contains(got, "ignored") {
		t.Fatalf("unexpected parsed script: %q", got)
	}

	tomlBasic := "[setup]\nscript = \"echo hi\\n\"\n"
	gotBasic, ok, err := ParseCodexEnvironmentSetupScript(tomlBasic)
	if err != nil || !ok || gotBasic != "echo hi\n" {
		t.Fatalf("unexpected basic script parse: got=%q ok=%v err=%v", gotBasic, ok, err)
	}

	// Host-neutral .jtao/worktree-setup.sh takes precedence over .codex/environments/environment.toml.
	dir := t.TempDir()
	codexEnv := filepath.Join(dir, ".codex", "environments", "environment.toml")
	if err := os.MkdirAll(filepath.Dir(codexEnv), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexEnv, []byte(tomlLiteral), 0o644); err != nil {
		t.Fatal(err)
	}

	src, err := ResolveWorktreeSetup("codex", dir)
	if err != nil || src == nil || src.ConfigPath != ".codex/environments/environment.toml" {
		t.Fatalf("expected codex environment.toml resolved, got %+v err=%v", src, err)
	}

	jtaoHook := filepath.Join(dir, ".jtao", "worktree-setup.sh")
	if err := os.MkdirAll(filepath.Dir(jtaoHook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jtaoHook, []byte("echo neutral\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	src, err = ResolveWorktreeSetup("codex", dir)
	if err != nil || src == nil || src.ConfigPath != ".jtao/worktree-setup.sh" {
		t.Fatalf("expected .jtao/worktree-setup.sh override, got %+v err=%v", src, err)
	}
}

func TestPrepareWithOptionsRunsSetupAndFailsClosed(t *testing.T) {
	repo := initTestGitRepo(t)
	envPath := filepath.Join(repo, ".codex", "environments", "environment.toml")
	if err := os.MkdirAll(filepath.Dir(envPath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := "version = 1\n[setup]\nscript = '''\necho ok > .setup-ran\n'''\n"
	if err := os.WriteFile(envPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(repo, "add", ".codex"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(repo, "commit", "-m", "chore: add environment.toml"); err != nil {
		t.Fatal(err)
	}

	var mgr WorktreeManager
	wt, err := mgr.PrepareWithOptions(context.Background(), WorktreePrepareOptions{
		WorkspaceRoot: repo,
		RunID:         "run-setup-ok",
		Provider:      "codex",
	})
	if err != nil {
		t.Fatalf("PrepareWithOptions: %v", err)
	}
	defer func() { _, _ = mgr.Finalize(repo, wt, "done", false, true) }()

	if wt.SetupSource != ".codex/environments/environment.toml" {
		t.Fatalf("expected setupSource recorded, got %q", wt.SetupSource)
	}
	if _, err := os.Stat(filepath.Join(wt.Path, ".setup-ran")); err != nil {
		t.Fatalf("expected setup script artifact inside worktree: %v", err)
	}

	// Failing setup script must fail closed and remove the broken worktree.
	badContent := "version = 1\n[setup]\nscript = '''\necho boom >&2\nexit 17\n'''\n"
	if err := os.WriteFile(envPath, []byte(badContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(repo, "commit", "-am", "chore: break setup"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.PrepareWithOptions(context.Background(), WorktreePrepareOptions{
		WorkspaceRoot: repo,
		RunID:         "run-setup-fail",
		Provider:      "codex",
	}); err == nil {
		t.Fatalf("expected PrepareWithOptions to fail when setup script exits non-zero")
	}
}

func TestIntegrateWorktreeRebasesOntoAdvancedPrimaryWithoutMergeCommit(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepo(t)

	var mgr WorktreeManager
	wt, err := mgr.PrepareWithOptions(ctx, WorktreePrepareOptions{
		WorkspaceRoot: repo,
		RunID:         "run-rebase",
		Provider:      "codex",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = mgr.Finalize(repo, wt, "done", false, true) }()

	// Simulate task work inside the isolated worktree.
	if err := os.WriteFile(filepath.Join(wt.Path, "feature.txt"), []byte("from worktree\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate concurrent progress on the primary worktree branch.
	if err := os.WriteFile(filepath.Join(repo, "concurrent.txt"), []byte("from primary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(repo, "add", "concurrent.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(repo, "commit", "-m", "feat: concurrent primary commit"); err != nil {
		t.Fatal(err)
	}
	primaryBefore, err := runGit(repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	res, err := IntegrateWorktree(ctx, IntegrateWorktreeInput{
		WorkspaceRoot: repo,
		Worktree:      wt,
		WorkItemID:    "wi-feature",
		Title:         "Add feature file",
	})
	if err != nil {
		t.Fatalf("IntegrateWorktree error: %v", err)
	}
	if res.Status != "integrated" || res.PrimaryBranch != "main" {
		t.Fatalf("expected integrated onto main, got %+v", res)
	}
	if res.PrimaryHeadBefore != primaryBefore || res.PrimaryHeadAfter != res.CommitSHA {
		t.Fatalf("unexpected HEAD transition: %+v", res)
	}

	// Verify linear history (parent of integrated commit is primaryBefore, zero merge commits).
	parents, err := runGit(repo, "rev-list", "--parents", "-n", "1", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(parents)
	if len(fields) != 2 || fields[1] != primaryBefore {
		t.Fatalf("expected linear single-parent rebase onto %s, got %q", primaryBefore, parents)
	}

	// Both concurrent and worktree files exist in primary worktree.
	if _, err := os.Stat(filepath.Join(repo, "feature.txt")); err != nil {
		t.Fatalf("feature.txt missing in primary: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "concurrent.txt")); err != nil {
		t.Fatalf("concurrent.txt missing in primary: %v", err)
	}

	// Lock directory must be released after integration.
	commonDir, _ := ResolveGitCommonDir(repo)
	if _, err := os.Stat(filepath.Join(commonDir, DefaultIntegrationLockName)); !os.IsNotExist(err) {
		t.Fatalf("expected integration lock released")
	}
}

func TestIntegrateWorktreeDirtyPrimaryAndConflictPreserveWorktree(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepo(t)

	var mgr WorktreeManager
	wt, err := mgr.PrepareWithOptions(ctx, WorktreePrepareOptions{
		WorkspaceRoot: repo,
		RunID:         "run-dirty",
		Provider:      "codex",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = mgr.Finalize(repo, wt, "done", false, true) }()

	if err := os.WriteFile(filepath.Join(wt.Path, "README.md"), []byte("worktree line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Dirty primary blocks integration safely without overwriting primary.
	if err := os.WriteFile(filepath.Join(repo, "uncommitted.txt"), []byte("wip\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resDirty, err := IntegrateWorktree(ctx, IntegrateWorktreeInput{
		WorkspaceRoot: repo,
		Worktree:      wt,
		WorkItemID:    "wi-dirty",
		Title:         "Update README",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resDirty.Status != "blocked" || resDirty.CommitSHA == "" {
		t.Fatalf("expected blocked with committed worktree SHA, got %+v", resDirty)
	}

	// 2. Clean primary with a conflicting commit on README.md -> conflict, rebase aborted cleanly.
	_ = os.Remove(filepath.Join(repo, "uncommitted.txt"))
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("conflicting primary line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(repo, "commit", "-am", "feat: conflicting README"); err != nil {
		t.Fatal(err)
	}

	resConflict, err := IntegrateWorktree(ctx, IntegrateWorktreeInput{
		WorkspaceRoot: repo,
		Worktree:      wt,
		WorkItemID:    "wi-dirty",
		Title:         "Update README",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resConflict.Status != "conflict" {
		t.Fatalf("expected conflict status, got %+v", resConflict)
	}
}

func TestAcquireIntegrationLockReclaimsStalePID(t *testing.T) {
	dir := t.TempDir()
	lockDir := filepath.Join(dir, DefaultIntegrationLockName)
	if err := os.Mkdir(lockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	ownerJSON := `{"pid":999999,"hostname":"` + host + `","workItemId":"stale","acquiredAt":"2020-01-01T00:00:00Z"}`
	if err := os.WriteFile(filepath.Join(lockDir, "owner.json"), []byte(ownerJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	release, err := acquireIntegrationLock(context.Background(), lockDir, "wi-fresh", "/tmp/wt", 2*time.Second)
	if err != nil {
		t.Fatalf("expected stale lock reclaimed, got %v", err)
	}
	release()
	if _, err := os.Stat(lockDir); !os.IsNotExist(err) {
		t.Fatalf("expected lock dir removed on release")
	}
}

func TestPushPrimaryWorktreeFromPrimaryAndLinkedWorktree(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepo(t)
	bare := t.TempDir()
	if _, err := runGit(bare, "init", "--bare"); err != nil {
		t.Fatalf("git init --bare: %v", err)
	}
	if _, err := runGit(repo, "remote", "add", "origin", bare); err != nil {
		t.Fatalf("git remote add origin: %v", err)
	}

	// Create a linked worktree and call PushPrimaryWorktree with the linked worktree path.
	var mgr WorktreeManager
	wt, err := mgr.PrepareWithOptions(ctx, WorktreePrepareOptions{
		WorkspaceRoot: repo,
		RunID:         "run-push",
		SkipSetup:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = mgr.Finalize(repo, wt, "done", false, true) }()

	// First push sets upstream on origin/main from primary worktree.
	res1, err := PushPrimaryWorktree(ctx, wt.Path)
	if err != nil {
		t.Fatalf("PushPrimaryWorktree first push: %v", err)
	}
	if res1.Branch != "main" || res1.AlreadyUpToDate {
		t.Fatalf("unexpected first push result: %+v", res1)
	}

	// Second push with no new commits reports AlreadyUpToDate=true.
	res2, err := PushPrimaryWorktree(ctx, repo)
	if err != nil {
		t.Fatalf("PushPrimaryWorktree second push: %v", err)
	}
	if !res2.AlreadyUpToDate || res2.Branch != "main" {
		t.Fatalf("expected alreadyUpToDate on second push, got %+v", res2)
	}
}
