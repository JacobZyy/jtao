package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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

func TestInspectWorktreeCommitState(t *testing.T) {
	for _, status := range []string{"noop", "dirty", "ready", "rebase-in-progress", "merge-commit", "invalid-base"} {
		t.Run(status, func(t *testing.T) {
			repo := initTestGitRepo(t)
			source := addIntegrationTestWorktree(t, repo)
			initialHead := integrationTestGit(t, source, "rev-parse", "HEAD")
			writeIntegrationTestFile(t, source, ".jtao/runtime.db", "runtime")

			var wantDirty []string
			switch status {
			case "dirty":
				wantDirty = []string{"notes/便签\nwith space "}
				writeIntegrationTestFile(t, source, wantDirty[0], "uncommitted")
			case "ready":
				commitIntegrationTestFile(t, source, "feature.txt", "feature")
				integrationTestGit(t, source, "commit", "--allow-empty", "-m", "second commit")
			case "rebase-in-progress":
				commitIntegrationTestFile(t, source, "feature.txt", "feature")
				if _, err := runGit(source, "rebase", "--exec", "false", initialHead); err == nil || !IsRebaseInProgress(source) {
					t.Fatalf("expected a paused rebase, got %v", err)
				}
			case "merge-commit":
				commitIntegrationTestFile(t, source, "feature.txt", "feature")
				commitIntegrationTestFile(t, repo, "primary.txt", "primary")
				integrationTestGit(t, source, "merge", "--no-ff", "--no-edit", "main")
				integrationTestGit(t, source, "commit", "--allow-empty", "-m", "commit after merge")
			case "invalid-base":
				commitIntegrationTestFile(t, repo, "primary.txt", "primary")
				initialHead = integrationTestGit(t, repo, "rev-parse", "HEAD")
			}

			wantHead := integrationTestGit(t, source, "rev-parse", "HEAD")
			state, err := InspectWorktreeCommitState(source, initialHead)
			if err != nil || state.Status != status || state.SourceHead != wantHead || !slices.Equal(state.DirtyFiles, wantDirty) {
				t.Fatalf("expected %s at %s with dirty files %q, got %+v (%v)", status, wantHead, wantDirty, state, err)
			}
			if status == "rebase-in-progress" && !IsRebaseInProgress(source) {
				t.Fatal("inspection modified the paused rebase")
			}
		})
	}
}

func TestFastForwardPrimaryFromWorktreeIgnoresRuntimeFilesAndUsesCurrentBranch(t *testing.T) {
	repo := initTestGitRepo(t)
	source := addIntegrationTestWorktree(t, repo)
	primaryHead := integrationTestGit(t, repo, "rev-parse", "HEAD")
	commitIntegrationTestFile(t, source, "feature.txt", "feature")
	state, err := InspectWorktreeCommitState(source, primaryHead)
	if err != nil || state.Status != "ready" {
		t.Fatalf("expected a ready source, got %+v (%v)", state, err)
	}
	integrationTestGit(t, repo, "switch", "-c", "release")
	writeIntegrationTestFile(t, repo, ".jtao/runtime.db", "runtime")

	result, err := FastForwardPrimaryFromWorktree(t.Context(), source, state.SourceHead, t.Name())
	if err != nil || result.Status != "integrated" || result.PrimaryBranch != "release" || len(result.DirtyFiles) != 0 {
		t.Fatalf("expected fast-forward of release with just runtime files, got %+v (%v)", result, err)
	}
	if result.PrimaryHeadBefore != primaryHead || result.PrimaryHeadAfter != state.SourceHead || integrationTestGit(t, repo, "rev-parse", "HEAD") != state.SourceHead {
		t.Fatalf("unexpected HEAD transition: %+v", result)
	}
	if main := integrationTestGit(t, repo, "rev-parse", "main"); main != primaryHead {
		t.Fatalf("main was advanced to %s", main)
	}
	assertIntegrationTestFile(t, repo, "feature.txt", "feature")
	assertIntegrationTestFile(t, repo, ".jtao/runtime.db", "runtime")
	assertIntegrationLockReleased(t, repo)

	result, err = FastForwardPrimaryFromWorktree(t.Context(), source, state.SourceHead, t.Name())
	if err != nil || result.Status != "noop" || result.PrimaryHeadBefore != state.SourceHead || result.PrimaryHeadAfter != state.SourceHead {
		t.Fatalf("expected an already-integrated no-op, got %+v (%v)", result, err)
	}
	assertIntegrationLockReleased(t, repo)
}

func TestFastForwardPrimaryFromWorktreePreservesUnrelatedDirtyFiles(t *testing.T) {
	repo := initTestGitRepo(t)
	source := addIntegrationTestWorktree(t, repo)
	primaryHead := integrationTestGit(t, repo, "rev-parse", "HEAD")
	commitIntegrationTestFile(t, source, "feature.txt", "feature")
	sourceHead := integrationTestGit(t, source, "rev-parse", "HEAD")

	integrationTestGit(t, repo, "config", "merge.autostash", "true")
	writeIntegrationTestFile(t, repo, "README.md", "staged edit")
	integrationTestGit(t, repo, "add", "README.md")
	writeIntegrationTestFile(t, repo, "README.md", "staged edit\nplus unstaged edit")
	const untrackedPath = "notes/untracked\nwith space "
	writeIntegrationTestFile(t, repo, untrackedPath, "untracked")
	writeIntegrationTestFile(t, repo, ".jtao/runtime.db", "runtime")
	stagedBefore := integrationTestGit(t, repo, "diff", "--cached", "--binary")
	statusBefore := integrationTestGit(t, repo, "status", "--porcelain=v1", "--untracked-files=all")
	stashBefore := integrationTestGit(t, repo, "stash", "list")

	result, err := FastForwardPrimaryFromWorktree(t.Context(), source, sourceHead, t.Name())
	if err != nil || result.Status != "integrated" || result.PrimaryHeadBefore != primaryHead || result.PrimaryHeadAfter != sourceHead || !slices.Equal(result.DirtyFiles, []string{"README.md", untrackedPath}) {
		t.Fatalf("expected fast-forward preserving the dirty worktree, got %+v (%v)", result, err)
	}
	if head := integrationTestGit(t, repo, "rev-parse", "HEAD"); head != sourceHead {
		t.Fatalf("primary HEAD = %s, want source commit %s", head, sourceHead)
	}
	if stagedAfter := integrationTestGit(t, repo, "diff", "--cached", "--binary"); stagedAfter != stagedBefore {
		t.Fatalf("staged changes changed:\n%s", stagedAfter)
	}
	if statusAfter := integrationTestGit(t, repo, "status", "--porcelain=v1", "--untracked-files=all"); statusAfter != statusBefore {
		t.Fatalf("dirty status changed:\n%s", statusAfter)
	}
	if stashAfter := integrationTestGit(t, repo, "stash", "list"); stashAfter != stashBefore {
		t.Fatalf("stash changed: %q", stashAfter)
	}
	assertIntegrationTestFile(t, repo, "README.md", "staged edit\nplus unstaged edit")
	assertIntegrationTestFile(t, repo, untrackedPath, "untracked")
	assertIntegrationTestFile(t, repo, ".jtao/runtime.db", "runtime")
	assertIntegrationTestFile(t, repo, "feature.txt", "feature")
	assertIntegrationLockReleased(t, repo)
}

func TestFastForwardPrimaryFromWorktreePreservesWorktreeWhenPrimaryCannotAdvance(t *testing.T) {
	for _, test := range []struct {
		name       string
		prepare    func(t *testing.T, repo, source string)
		dirtyFiles []string
		reason     string
	}{
		{
			name: "overlap with old path of staged rename",
			prepare: func(t *testing.T, repo, source string) {
				commitIntegrationTestFile(t, source, "README.md", "incoming README")
				integrationTestGit(t, repo, "mv", "README.md", "notes.md")
			},
			dirtyFiles: []string{"README.md", "notes.md"},
			reason:     "overlap incoming commits",
		},
		{
			name: "overlap with a path restored by a later commit",
			prepare: func(t *testing.T, repo, source string) {
				commitIntegrationTestFile(t, source, "README.md", "intermediate edit")
				commitIntegrationTestFile(t, source, "README.md", "init\n")
				writeIntegrationTestFile(t, repo, "README.md", "local edit")
			},
			dirtyFiles: []string{"README.md"},
			reason:     "overlap incoming commits",
		},
		{
			name: "git refuses to overwrite an ignored file",
			prepare: func(t *testing.T, repo, source string) {
				writeIntegrationTestFile(t, repo, ".git/info/exclude", "/feature.txt\n")
				writeIntegrationTestFile(t, repo, "feature.txt", "local ignored file")
				writeIntegrationTestFile(t, repo, "README.md", "local edit")
			},
			dirtyFiles: []string{"README.md"},
			reason:     "fast-forward refused",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := initTestGitRepo(t)
			source := addIntegrationTestWorktree(t, repo)
			primaryHead := integrationTestGit(t, repo, "rev-parse", "HEAD")
			commitIntegrationTestFile(t, source, "feature.txt", "incoming feature")
			integrationTestGit(t, repo, "config", "merge.autostash", "true")
			test.prepare(t, repo, source)
			sourceHead := integrationTestGit(t, source, "rev-parse", "HEAD")
			stagedBefore := integrationTestGit(t, repo, "diff", "--cached", "--binary")
			unstagedBefore := integrationTestGit(t, repo, "diff", "--binary")
			stashBefore := integrationTestGit(t, repo, "stash", "list")

			result, err := FastForwardPrimaryFromWorktree(t.Context(), source, sourceHead, t.Name())
			if err != nil || result.Status != "dirty-primary" || result.PrimaryHeadBefore != primaryHead || result.CommitSHA != sourceHead || !slices.Equal(result.DirtyFiles, test.dirtyFiles) || !strings.Contains(result.Reason, test.reason) {
				t.Fatalf("expected dirty-primary with %q and %q, got %+v (%v)", test.dirtyFiles, test.reason, result, err)
			}
			if head := integrationTestGit(t, repo, "rev-parse", "HEAD"); head != primaryHead {
				t.Fatalf("primary HEAD changed to %s", head)
			}
			if head := integrationTestGit(t, source, "rev-parse", "HEAD"); head != sourceHead {
				t.Fatalf("source HEAD changed to %s", head)
			}
			if stagedAfter := integrationTestGit(t, repo, "diff", "--cached", "--binary"); stagedAfter != stagedBefore {
				t.Fatalf("staged changes changed:\n%s", stagedAfter)
			}
			if unstagedAfter := integrationTestGit(t, repo, "diff", "--binary"); unstagedAfter != unstagedBefore {
				t.Fatalf("unstaged changes changed:\n%s", unstagedAfter)
			}
			if stashAfter := integrationTestGit(t, repo, "stash", "list"); stashAfter != stashBefore {
				t.Fatalf("stash changed: %q", stashAfter)
			}
			if test.reason == "fast-forward refused" {
				assertIntegrationTestFile(t, repo, "feature.txt", "local ignored file")
			}
			assertIntegrationTestFile(t, source, "feature.txt", "incoming feature")
			assertIntegrationLockReleased(t, repo)
		})
	}
}

func TestFastForwardPrimaryFromWorktreeReturnsLatestStaleBase(t *testing.T) {
	repo := initTestGitRepo(t)
	source := addIntegrationTestWorktree(t, repo)
	commitIntegrationTestFile(t, source, "feature.txt", "feature")
	sourceHead := integrationTestGit(t, source, "rev-parse", "HEAD")
	commitIntegrationTestFile(t, repo, "primary.txt", "concurrent primary commit")
	latestPrimaryHead := integrationTestGit(t, repo, "rev-parse", "HEAD")
	writeIntegrationTestFile(t, repo, "feature.txt", "overlapping primary change")

	result, err := FastForwardPrimaryFromWorktree(t.Context(), source, sourceHead, t.Name())
	if err != nil || result.Status != "stale-base" || result.PrimaryHeadBefore != latestPrimaryHead {
		t.Fatalf("expected stale-base with latest primary HEAD %s, got %+v (%v)", latestPrimaryHead, result, err)
	}
	if head := integrationTestGit(t, repo, "rev-parse", "HEAD"); head != latestPrimaryHead {
		t.Fatalf("primary HEAD changed to %s", head)
	}
	if head := integrationTestGit(t, source, "rev-parse", "HEAD"); head != sourceHead {
		t.Fatalf("source HEAD changed to %s", head)
	}
	assertIntegrationTestFile(t, repo, "feature.txt", "overlapping primary change")
	assertIntegrationTestFile(t, source, "feature.txt", "feature")
	assertIntegrationLockReleased(t, repo)
}

func TestFastForwardPrimaryFromWorktreeWaitsForIntegrationLock(t *testing.T) {
	repo := initTestGitRepo(t)
	source := addIntegrationTestWorktree(t, repo)
	primaryHead := integrationTestGit(t, repo, "rev-parse", "HEAD")
	commitIntegrationTestFile(t, source, "feature.txt", "feature")
	sourceHead := integrationTestGit(t, source, "rev-parse", "HEAD")
	lockDir := filepath.Join(repo, ".git", DefaultIntegrationLockName)
	release, err := acquireIntegrationLock(t.Context(), lockDir, "other-item", source, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if result, err := FastForwardPrimaryFromWorktree(ctx, source, sourceHead, t.Name()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected to wait for the existing lock, got %+v (%v)", result, err)
	}
	if head := integrationTestGit(t, repo, "rev-parse", "HEAD"); head != primaryHead {
		t.Fatalf("primary HEAD changed to %s while lock was held", head)
	}
	if _, err := os.Stat(lockDir); err != nil {
		t.Fatalf("existing lock removed: %v", err)
	}
}

func addIntegrationTestWorktree(t *testing.T, repo string) string {
	t.Helper()
	source := filepath.Join(t.TempDir(), "source")
	integrationTestGit(t, repo, "worktree", "add", "--detach", source, "HEAD")
	return source
}

func integrationTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func commitIntegrationTestFile(t *testing.T, dir, path, content string) {
	t.Helper()
	writeIntegrationTestFile(t, dir, path, content)
	integrationTestGit(t, dir, "add", "--", path)
	integrationTestGit(t, dir, "commit", "-m", "update "+path)
}

func writeIntegrationTestFile(t *testing.T, dir, path, content string) {
	t.Helper()
	fullPath := filepath.Join(dir, path)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertIntegrationTestFile(t *testing.T, dir, path, want string) {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(dir, path))
	if err != nil || string(content) != want {
		t.Fatalf("%s = %q, want %q (%v)", path, content, want, err)
	}
}

func assertIntegrationLockReleased(t *testing.T, repo string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(repo, ".git", DefaultIntegrationLockName)); !os.IsNotExist(err) {
		t.Fatalf("expected integration lock released, stat error: %v", err)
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

func TestBuildWorkItemCommitMessageCommitlintFriendly(t *testing.T) {
	msg := buildWorkItemCommitMessage(
		"pc-reschedule-pickup-fe-alignment",
		"PC 改约前端契约同步、真回显与轮询对齐（续接后端 ef3655f）。",
	)
	header := strings.SplitN(msg, "\n", 2)[0]
	if !strings.HasPrefix(header, "chore(jtao): pc ") {
		t.Fatalf("expected lowercase subject avoiding sentence-case, got %q", header)
	}
	if strings.HasSuffix(header, "。") || strings.HasSuffix(header, ".") {
		t.Fatalf("expected trailing punctuation trimmed, got %q", header)
	}
	if len([]rune(header)) > conventionalMaxHeaderRunes {
		t.Fatalf("expected header <= %d runes, got %d (%q)", conventionalMaxHeaderRunes, len([]rune(header)), header)
	}
	if !strings.Contains(msg, "\n\nWorkItem: pc-reschedule-pickup-fe-alignment") {
		t.Fatalf("expected WorkItem footer, got %q", msg)
	}

	longTitle := "API Refactor: Sync Very Long Title With Uppercase Words And Trailing Full Stop That Definitely Exceeds Seventy Two Characters."
	longHeader := strings.SplitN(buildWorkItemCommitMessage("wi-long", longTitle), "\n", 2)[0]
	if len([]rune(longHeader)) > conventionalMaxHeaderRunes {
		t.Fatalf("expected truncated header <= %d runes, got %d (%q)", conventionalMaxHeaderRunes, len([]rune(longHeader)), longHeader)
	}
	if longHeader != strings.ToLower(longHeader) {
		t.Fatalf("expected all-lowercase ASCII header, got %q", longHeader)
	}

	fallback := buildFallbackCommitMessage("PC_Reschedule/Pickup FE Alignment!")
	if fallback != "chore: pc-reschedule-pickup-fe-alignment" {
		t.Fatalf("unexpected fallback commit message: %q", fallback)
	}
}

func TestIntegrateWorktreeRespectsCommitlintAndFallsBackOnScopeEnum(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepo(t)
	hooksDir := filepath.Join(repo, ".git", "hooks")

	// 1. Standard commitlint-style commit-msg hook rejecting uppercase subjects, >72 chars, or trailing period.
	commitMsgHook := filepath.Join(hooksDir, "commit-msg")
	standardHookScript := `#!/bin/sh
header=$(head -n 1 "$1")
subject=$(printf '%s' "$header" | sed -E 's/^[a-z]+(\([^)]+\))?: //')
if printf '%s' "$subject" | grep -q '[A-Z]'; then
  echo "✖   subject must not be sentence-case [subject-case]" >&2
  echo "Get help: https://github.com/conventional-changelog/commitlint/#what-is-commitlint" >&2
  exit 1
fi
if printf '%s' "$header" | grep -qE '[.。]$'; then
  echo "✖   subject may not end with full stop [subject-full-stop]" >&2
  exit 1
fi
if [ "${#header}" -gt 120 ]; then
  echo "✖   header must not be longer than 72 characters [header-max-length]" >&2
  exit 1
fi
exit 0
`
	if err := os.WriteFile(commitMsgHook, []byte(standardHookScript), 0o755); err != nil {
		t.Fatal(err)
	}

	var mgr WorktreeManager
	wt1, err := mgr.PrepareWithOptions(ctx, WorktreePrepareOptions{
		WorkspaceRoot: repo,
		RunID:         "run-commitlint-1",
		SkipSetup:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = mgr.Finalize(repo, wt1, "done", false, true) }()

	if err := os.WriteFile(filepath.Join(wt1.Path, "fe.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res1, err := IntegrateWorktree(ctx, IntegrateWorktreeInput{
		WorkspaceRoot: repo,
		Worktree:      wt1,
		WorkItemID:    "pc-reschedule-pickup-fe-alignment",
		Title:         "PC 改约前端契约同步、真回显与轮询对齐（续接后端 ef3655f）。",
	})
	if err != nil {
		t.Fatalf("IntegrateWorktree error: %v", err)
	}
	if res1.Status != "integrated" {
		t.Fatalf("expected integrated under standard commitlint hook, got %+v", res1)
	}
	if !strings.HasPrefix(res1.CommitMessage, "chore(jtao): pc ") {
		t.Fatalf("expected sanitized header, got %q", res1.CommitMessage)
	}

	// 2. Stricter custom commitlint hook also rejecting (jtao) via scope-enum -> should fall back to scopeless chore: <slug>.
	strictHookScript := `#!/bin/sh
header=$(head -n 1 "$1")
if printf '%s' "$header" | grep -q '(jtao)'; then
  echo "✖   scope must be one of [ui, api] [scope-enum]" >&2
  echo "commitlint failed" >&2
  exit 1
fi
exit 0
`
	if err := os.WriteFile(commitMsgHook, []byte(strictHookScript), 0o755); err != nil {
		t.Fatal(err)
	}

	wt2, err := mgr.PrepareWithOptions(ctx, WorktreePrepareOptions{
		WorkspaceRoot: repo,
		RunID:         "run-commitlint-2",
		SkipSetup:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = mgr.Finalize(repo, wt2, "done", false, true) }()

	if err := os.WriteFile(filepath.Join(wt2.Path, "fe2.txt"), []byte("ok2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := IntegrateWorktree(ctx, IntegrateWorktreeInput{
		WorkspaceRoot: repo,
		Worktree:      wt2,
		WorkItemID:    "pc-reschedule-pickup-fe-alignment",
		Title:         "PC 改约前端契约同步",
	})
	if err != nil {
		t.Fatalf("IntegrateWorktree strict hook error: %v", err)
	}
	if res2.Status != "integrated" {
		t.Fatalf("expected integrated via fallback message under scope-enum hook, got %+v", res2)
	}
	if res2.CommitMessage != "chore: pc-reschedule-pickup-fe-alignment" {
		t.Fatalf("expected fallback commit message, got %q", res2.CommitMessage)
	}

	// 3. Pre-commit code quality failure MUST NOT be bypassed or retried as a commit-msg error.
	_ = os.Remove(commitMsgHook)
	preCommitHook := filepath.Join(hooksDir, "pre-commit")
	if err := os.WriteFile(preCommitHook, []byte("#!/bin/sh\necho 'eslint: 2 errors found' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	wt3, err := mgr.PrepareWithOptions(ctx, WorktreePrepareOptions{
		WorkspaceRoot: repo,
		RunID:         "run-precommit-fail",
		SkipSetup:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = mgr.Finalize(repo, wt3, "done", false, true) }()

	if err := os.WriteFile(filepath.Join(wt3.Path, "bad.ts"), []byte("const x = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res3, err := IntegrateWorktree(ctx, IntegrateWorktreeInput{
		WorkspaceRoot: repo,
		Worktree:      wt3,
		WorkItemID:    "wi-eslint-fail",
		Title:         "Lint failure test",
	})
	if err != nil {
		t.Fatalf("IntegrateWorktree pre-commit error: %v", err)
	}
	if res3.Status != "blocked" || !strings.Contains(res3.Reason, "eslint: 2 errors found") {
		t.Fatalf("expected blocked preserving eslint error without bypassing hook, got %+v", res3)
	}
}

func TestIsCommitPushedAndOnHeadAcrossPullRebase(t *testing.T) {
	bare := t.TempDir()
	if _, err := runGit(bare, "init", "--bare"); err != nil {
		t.Fatalf("git init --bare: %v", err)
	}

	primary := initTestGitRepo(t)
	if _, err := runGit(primary, "remote", "add", "origin", bare); err != nil {
		t.Fatalf("add origin: %v", err)
	}
	if _, err := runGit(primary, "push", "-u", "origin", "main"); err != nil {
		t.Fatalf("initial push: %v", err)
	}

	peer := t.TempDir()
	if _, err := runGit(peer, "clone", bare, "."); err != nil {
		t.Fatalf("clone peer: %v", err)
	}
	if _, err := runGit(peer, "config", "user.name", "Peer User"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(peer, "config", "user.email", "peer@example.com"); err != nil {
		t.Fatal(err)
	}

	commitFile := func(dir, name, content, msg string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(dir, "add", name); err != nil {
			t.Fatalf("git add %s: %v", name, err)
		}
		if _, err := runGit(dir, "commit", "-m", msg); err != nil {
			t.Fatalf("git commit %s: %v", msg, err)
		}
		sha, err := runGit(dir, "rev-parse", "HEAD")
		if err != nil {
			t.Fatalf("rev-parse HEAD: %v", err)
		}
		return sha
	}

	// Primary creates two integrated commits locally.
	c1 := commitFile(primary, "feat1.txt", "feat 1\n", "feat: first integrated commit")
	c2 := commitFile(primary, "feat2.txt", "feat 2\n", "feat: second integrated commit")

	if !IsCommitOnHead(primary, c1) || !IsCommitOnHead(primary, c2) {
		t.Fatalf("expected c1 and c2 on HEAD before rebase")
	}
	if IsCommitPushed(primary, c1, "origin/main") || IsCommitPushed(primary, c2, "origin/main") {
		t.Fatalf("expected c1 and c2 not pushed before push")
	}

	// Peer pushes an upstream commit so primary must pull --rebase before pushing.
	commitFile(peer, "upstream1.txt", "peer 1\n", "chore: peer commit 1")
	if _, err := runGit(peer, "push", "origin", "main"); err != nil {
		t.Fatalf("peer push 1: %v", err)
	}
	if _, err := runGit(primary, "fetch", "origin"); err != nil {
		t.Fatalf("primary fetch: %v", err)
	}
	if IsCommitPushed(primary, c1, "origin/main") || IsCommitPushed(primary, c2, "origin/main") {
		t.Fatalf("expected c1 and c2 still unpushed after fetch only")
	}

	// Rebase locally without pushing yet: old SHAs are now dangling, but patch-equivalent commits are on HEAD.
	if _, err := runGit(primary, "pull", "--rebase", "origin", "main"); err != nil {
		t.Fatalf("primary pull --rebase 1: %v", err)
	}
	if !IsCommitOnHead(primary, c1) || !IsCommitOnHead(primary, c2) {
		t.Fatalf("expected rebased c1 and c2 to remain detectable on HEAD")
	}
	if IsCommitPushed(primary, c1, "origin/main") || IsCommitPushed(primary, c2, "origin/main") {
		t.Fatalf("expected rebased c1 and c2 to stay unpushed before git push")
	}

	// Push rebased branch: original pre-rebase SHAs (full and short) should now report pushed.
	if _, err := runGit(primary, "push", "origin", "main"); err != nil {
		t.Fatalf("primary push 1: %v", err)
	}
	if !IsCommitPushed(primary, c1, "origin/main") || !IsCommitPushed(primary, c2, "origin/main") {
		t.Fatalf("expected rebased c1 and c2 to report pushed after push")
	}
	if !IsCommitPushed(primary, c1[:8], "origin/main") {
		t.Fatalf("expected short pre-rebase SHA to report pushed")
	}

	// A dropped commit that never reaches HEAD or origin must stay false.
	dropped := commitFile(primary, "dropped.txt", "temp\n", "chore: dropped commit")
	if _, err := runGit(primary, "reset", "--hard", "HEAD~1"); err != nil {
		t.Fatalf("reset dropped commit: %v", err)
	}
	if IsCommitOnHead(primary, dropped) || IsCommitPushed(primary, dropped, "origin/main") {
		t.Fatalf("expected dropped commit to be neither on HEAD nor pushed")
	}
}

func TestFetchPrimaryUpstreamAndRebaseOntoAheadRemote(t *testing.T) {
	ctx := context.Background()
	bare := t.TempDir()
	if _, err := runGit(bare, "init", "--bare"); err != nil {
		t.Fatalf("git init --bare: %v", err)
	}

	primary := initTestGitRepo(t)
	if _, err := runGit(primary, "remote", "add", "origin", bare); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(primary, "push", "-u", "origin", "main"); err != nil {
		t.Fatal(err)
	}

	peer := t.TempDir()
	if _, err := runGit(peer, "clone", bare, "."); err != nil {
		t.Fatal(err)
	}
	integrationTestGit(t, peer, "config", "user.name", "Peer User")
	integrationTestGit(t, peer, "config", "user.email", "peer@example.com")

	var mgr WorktreeManager
	wt, err := mgr.PrepareWithOptions(ctx, WorktreePrepareOptions{
		WorkspaceRoot: primary,
		RunID:         "run-ahead-remote",
		SkipSetup:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = mgr.Finalize(primary, wt, "done", false, true) }()
	commitIntegrationTestFile(t, wt.Path, "task.txt", "task change\n")

	// Peer creates a feature branch with a commit and merges --no-ff into main.
	integrationTestGit(t, peer, "checkout", "-b", "feat/peer")
	commitIntegrationTestFile(t, peer, "peer1.txt", "peer change\n")
	integrationTestGit(t, peer, "checkout", "main")
	integrationTestGit(t, peer, "merge", "--no-ff", "--no-edit", "feat/peer")
	integrationTestGit(t, peer, "push", "origin", "main")

	upstream := FetchPrimaryUpstream(ctx, primary)
	if upstream.BehindCount < 2 || upstream.AheadCount != 0 || upstream.Diverged || upstream.UpstreamHead == "" {
		t.Fatalf("unexpected upstream state: %+v", upstream)
	}
	state, err := InspectWorktreeForIntegrationWithUpstream(wt, upstream)
	if err != nil || state.Status != "ready" || state.UpstreamBehind != upstream.BehindCount {
		t.Fatalf("expected ready worktree state with upstream behind, got %+v (%v)", state, err)
	}
	rebaseRes := RebaseWorktreeOntoTarget(wt.Path, state, upstream)
	if rebaseRes.Status != "rebased" {
		t.Fatalf("expected clean rebase onto remote ahead, got %+v", rebaseRes)
	}
	stateAfter, err := InspectWorktreeForIntegrationWithUpstream(wt, upstream)
	if err != nil || stateAfter.Status != "ready" || !stateAfter.Rebased {
		t.Fatalf("expected ready rebased state (must ignore remote merge commit), got %+v (%v)", stateAfter, err)
	}
	advRes, err := AdvancePrimaryFromWorktree(ctx, wt.Path, stateAfter.SourceHead, "wi-remote", "", "")
	if err != nil || advRes.Status != "integrated" {
		t.Fatalf("expected fast-forward integration after remote rebase, got %+v (%v)", advRes, err)
	}
	pushRes, err := PushPrimaryWorktree(ctx, primary)
	if err != nil || pushRes.RebasedOntoUpstream {
		t.Fatalf("expected clean direct push after upstream sync, got %+v (%v)", pushRes, err)
	}
	assertIntegrationTestFile(t, primary, "peer1.txt", "peer change\n")
	assertIntegrationTestFile(t, primary, "task.txt", "task change\n")
}

func TestAdvancePrimaryFromWorktreeDivergedUpstreamSync(t *testing.T) {
	ctx := context.Background()
	bare := t.TempDir()
	if _, err := runGit(bare, "init", "--bare"); err != nil {
		t.Fatal(err)
	}

	primary := initTestGitRepo(t)
	integrationTestGit(t, primary, "remote", "add", "origin", bare)
	integrationTestGit(t, primary, "push", "-u", "origin", "main")

	peer := t.TempDir()
	integrationTestGit(t, peer, "clone", bare, ".")
	integrationTestGit(t, peer, "config", "user.name", "Peer User")
	integrationTestGit(t, peer, "config", "user.email", "peer@example.com")
	commitIntegrationTestFile(t, peer, "remote1.txt", "remote 1\n")
	commitIntegrationTestFile(t, peer, "remote2.txt", "remote 2\n")
	integrationTestGit(t, peer, "push", "origin", "main")

	// Primary creates an unpushed local commit L1, then worktree commits W on top of L1.
	commitIntegrationTestFile(t, primary, "local1.txt", "local 1\n")
	localL1 := integrationTestGit(t, primary, "rev-parse", "HEAD")

	var mgr WorktreeManager
	wt, err := mgr.PrepareWithOptions(ctx, WorktreePrepareOptions{
		WorkspaceRoot: primary,
		RunID:         "run-diverged",
		SkipSetup:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = mgr.Finalize(primary, wt, "done", false, true) }()
	commitIntegrationTestFile(t, wt.Path, "task.txt", "task on diverged\n")

	upstream := FetchPrimaryUpstream(ctx, primary)
	if upstream.BehindCount != 2 || upstream.AheadCount != 1 || !upstream.Diverged {
		t.Fatalf("expected diverged upstream (behind=2, ahead=1), got %+v", upstream)
	}
	state, err := InspectWorktreeForIntegrationWithUpstream(wt, upstream)
	if err != nil || state.Status != "ready" || !state.UpstreamDiverged {
		t.Fatalf("expected ready diverged state, got %+v (%v)", state, err)
	}
	rebaseRes := RebaseWorktreeOntoTarget(wt.Path, state, upstream)
	if rebaseRes.Status != "rebased" {
		t.Fatalf("expected clean diverged rebase, got %+v", rebaseRes)
	}
	stateAfter, err := InspectWorktreeForIntegrationWithUpstream(wt, upstream)
	if err != nil || stateAfter.Status != "ready" || stateAfter.SourceHead != rebaseRes.NewHead {
		t.Fatalf("expected ready rebased diverged state, got %+v (%v)", stateAfter, err)
	}

	// Staged changes in primary must pause cleanly as dirty-primary.
	writeIntegrationTestFile(t, primary, "staged.txt", "wip staged\n")
	integrationTestGit(t, primary, "add", "staged.txt")
	dirtyRes, err := AdvancePrimaryFromWorktree(ctx, wt.Path, stateAfter.SourceHead, "wi-div", state.PrimaryHead, upstream.UpstreamHead)
	if err != nil || dirtyRes.Status != "dirty-primary" {
		t.Fatalf("expected dirty-primary for staged file, got %+v (%v)", dirtyRes, err)
	}
	integrationTestGit(t, primary, "reset", "HEAD", "--", "staged.txt")
	if err := os.Remove(filepath.Join(primary, "staged.txt")); err != nil {
		t.Fatal(err)
	}

	// Overlapping untracked file must also pause cleanly as dirty-primary.
	writeIntegrationTestFile(t, primary, "remote1.txt", "untracked overlap\n")
	overlapRes, err := AdvancePrimaryFromWorktree(ctx, wt.Path, stateAfter.SourceHead, "wi-div", state.PrimaryHead, upstream.UpstreamHead)
	if err != nil || overlapRes.Status != "dirty-primary" {
		t.Fatalf("expected dirty-primary for overlapping untracked file, got %+v (%v)", overlapRes, err)
	}
	if err := os.Remove(filepath.Join(primary, "remote1.txt")); err != nil {
		t.Fatal(err)
	}

	// Unrelated untracked file must be preserved while primary advances cleanly.
	writeIntegrationTestFile(t, primary, "keep-me.txt", "keep\n")
	advRes, err := AdvancePrimaryFromWorktree(ctx, wt.Path, stateAfter.SourceHead, "wi-div", state.PrimaryHead, upstream.UpstreamHead)
	if err != nil || advRes.Status != "integrated" {
		t.Fatalf("expected integrated on diverged sync, got %+v (%v)", advRes, err)
	}
	assertIntegrationTestFile(t, primary, "keep-me.txt", "keep\n")
	assertIntegrationTestFile(t, primary, "remote1.txt", "remote 1\n")
	assertIntegrationTestFile(t, primary, "remote2.txt", "remote 2\n")
	assertIntegrationTestFile(t, primary, "local1.txt", "local 1\n")
	assertIntegrationTestFile(t, primary, "task.txt", "task on diverged\n")
	if !IsCommitOnHead(primary, localL1) {
		t.Fatalf("expected rebased local commit %s to remain detectable on HEAD", localL1)
	}
	if _, err := PushPrimaryWorktree(ctx, primary); err != nil {
		t.Fatalf("expected direct push after diverged sync: %v", err)
	}
}

func TestPushPrimaryWorktreeAutoRebasesOnNonFastForwardAndAbortsOnConflict(t *testing.T) {
	t.Run("auto-rebases clean non-fast-forward push", func(t *testing.T) {
		ctx := context.Background()
		bare := t.TempDir()
		integrationTestGit(t, bare, "init", "--bare")

		primary := initTestGitRepo(t)
		integrationTestGit(t, primary, "remote", "add", "origin", bare)
		integrationTestGit(t, primary, "push", "-u", "origin", "main")

		peer := t.TempDir()
		integrationTestGit(t, peer, "clone", bare, ".")
		integrationTestGit(t, peer, "config", "user.name", "Peer User")
		integrationTestGit(t, peer, "config", "user.email", "peer@example.com")
		commitIntegrationTestFile(t, peer, "peer-only.txt", "from peer\n")
		integrationTestGit(t, peer, "push", "origin", "main")

		commitIntegrationTestFile(t, primary, "local-only.txt", "from local\n")
		localSHA := integrationTestGit(t, primary, "rev-parse", "HEAD")

		res, err := PushPrimaryWorktree(ctx, primary)
		if err != nil {
			t.Fatalf("PushPrimaryWorktree auto-rebase failed: %v", err)
		}
		if !res.RebasedOntoUpstream || res.AlreadyUpToDate {
			t.Fatalf("expected RebasedOntoUpstream=true, got %+v", res)
		}
		if !IsCommitPushed(primary, localSHA, "origin/main") {
			t.Fatalf("expected original local commit %s to report pushed after auto-rebase push", localSHA)
		}
		assertIntegrationTestFile(t, primary, "peer-only.txt", "from peer\n")
		assertIntegrationTestFile(t, primary, "local-only.txt", "from local\n")
	})

	t.Run("aborts cleanly when auto-rebase conflicts", func(t *testing.T) {
		ctx := context.Background()
		bare := t.TempDir()
		integrationTestGit(t, bare, "init", "--bare")

		primary := initTestGitRepo(t)
		integrationTestGit(t, primary, "remote", "add", "origin", bare)
		integrationTestGit(t, primary, "push", "-u", "origin", "main")

		peer := t.TempDir()
		integrationTestGit(t, peer, "clone", bare, ".")
		integrationTestGit(t, peer, "config", "user.name", "Peer User")
		integrationTestGit(t, peer, "config", "user.email", "peer@example.com")
		commitIntegrationTestFile(t, peer, "README.md", "peer line\n")
		integrationTestGit(t, peer, "push", "origin", "main")

		commitIntegrationTestFile(t, primary, "README.md", "primary line\n")
		origHead := integrationTestGit(t, primary, "rev-parse", "HEAD")

		if _, err := PushPrimaryWorktree(ctx, primary); err == nil || !strings.Contains(err.Error(), "README.md") {
			t.Fatalf("expected conflict error mentioning README.md, got %v", err)
		}
		if IsRebaseInProgress(primary) {
			t.Fatalf("expected failed push auto-rebase to abort cleanly")
		}
		if head := integrationTestGit(t, primary, "rev-parse", "HEAD"); head != origHead {
			t.Fatalf("expected primary HEAD unchanged at %s, got %s", origHead, head)
		}
		assertIntegrationTestFile(t, primary, "README.md", "primary line\n")
	})
}
