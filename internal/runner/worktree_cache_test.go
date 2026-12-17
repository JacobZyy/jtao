package runner

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/configfile"
)

func cacheFixture(t *testing.T, ignore string) (string, WorktreeHandle) {
	t.Helper()
	repo := initTestGitRepo(t)
	t.Setenv("JTAO_CONFIG_PATH", filepath.Join(t.TempDir(), "config.json"))
	commitIntegrationTestFile(t, repo, ".gitignore", ignore)
	h, err := (WorktreeManager{}).Prepare(repo, "cache", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return repo, h
}

func TestCacheCleanupInherited(t *testing.T) {
	caches := []string{".codegraph", ".code-review-graph", ".umi", ".tanstack", ".output", ".wxt", ".parcel-cache", ".svelte-kit", ".angular", ".turbo", "tests/artifacts", "tmp", "custom/cache"}
	repo, h := cacheFixture(t, strings.Join(caches, "\n")+"\n.env.local\n.worktreeinclude\nsettings.local\n")
	writeIntegrationTestFile(t, filepath.Dir(os.Getenv("JTAO_CONFIG_PATH")), "config.json", `{"worktree":{"extraCleanupCaches":["custom/cache"]}}`)
	for _, c := range caches {
		writeIntegrationTestFile(t, h.Path, c+"/output", "build")
	}
	for _, root := range []string{repo, h.Path} {
		writeIntegrationTestFile(t, root, ".env.local", "local")
		writeIntegrationTestFile(t, root, ".worktreeinclude", "settings.local\n")
		writeIntegrationTestFile(t, root, "settings.local", "local")
	}
	if reason, err := checkWorktreeFiles(h.Path); reason != "" || err != nil {
		t.Fatal(reason, err)
	}
	for _, p := range []string{".env.local", ".worktreeinclude", "settings.local", "tmp/.env.local"} {
		original, _ := os.ReadFile(filepath.Join(h.Path, p))
		writeIntegrationTestFile(t, h.Path, p, "edits")
		if reason, err := checkWorktreeFiles(h.Path); reason != "ignored-local-files" || err != nil {
			t.Fatal(p, reason, err)
		}
		writeIntegrationTestFile(t, h.Path, p, string(original))
	}
}

func TestCacheEmptyWorkflow(t *testing.T) {
	_, h := cacheFixture(t, ".jtao/\n")
	path := ".jtao/workflow/workflow.db"
	writeIntegrationTestFile(t, h.Path, path, "")
	db, err := sql.Open("sqlite", filepath.Join(h.Path, path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, test := range []struct{ sql, want string }{
		{"PRAGMA journal_mode=WAL; CREATE TABLE work_items(id TEXT); CREATE TABLE runs(id TEXT)", ""},
		{"INSERT INTO runs VALUES ('x')", "ignored-local-files"},
	} {
		if _, err := db.Exec(test.sql); err != nil {
			t.Fatal(err)
		}
		if reason, err := checkWorktreeFiles(h.Path); reason != test.want || err != nil {
			t.Fatal(reason, err)
		}
	}
}

func TestCacheSharingAndStrip(t *testing.T) {
	repo, h := cacheFixture(t, "node_modules\ndist/\n.env.local\nbuild/\ntarget/\n")
	for _, root := range []string{repo, h.Path} {
		writeIntegrationTestFile(t, root, "package.json", "{}")
		writeIntegrationTestFile(t, root, "package-lock.json", "lock")
	}
	writeIntegrationTestFile(t, repo, "node_modules/pkg", "keep")
	setup := func(want bool) {
		t.Helper()
		if _, err := RunWorktreeSetup(t.Context(), h.Path, "codex", nil, 0); err != nil {
			t.Fatal(err)
		}
		_, err := os.Readlink(filepath.Join(h.Path, "node_modules"))
		if (err == nil) != want {
			t.Fatalf("link want %v: %v", want, err)
		}
	}
	writeIntegrationTestFile(t, h.Path, "package-lock.json", "different")
	setup(false)
	writeIntegrationTestFile(t, h.Path, "package-lock.json", "lock")
	writeIntegrationTestFile(t, h.Path, "pnpm-workspace.yaml", "")
	setup(false)
	if err := os.Remove(filepath.Join(h.Path, "pnpm-workspace.yaml")); err != nil {
		t.Fatal(err)
	}
	writeIntegrationTestFile(t, h.Path, "nested/package.json", "{}")
	setup(false)
	if err := os.Remove(filepath.Join(h.Path, "nested/package.json")); err != nil {
		t.Fatal(err)
	}
	writeIntegrationTestFile(t, filepath.Dir(os.Getenv("JTAO_CONFIG_PATH")), "config.json", `{"worktree":{"sharedCacheEnabled":false}}`)
	setup(false)
	if err := os.Remove(os.Getenv("JTAO_CONFIG_PATH")); err != nil {
		t.Fatal(err)
	}
	setup(true)
	integrationTestGit(t, h.Path, "add", "package.json", "package-lock.json")
	integrationTestGit(t, h.Path, "commit", "-m", "manifest")
	if reason, err := checkWorktreeFiles(h.Path); reason != "" || err != nil {
		t.Fatal(reason, err)
	}
	for _, p := range []string{"dist/out", "src/new.go", ".env.local", "build/.env.local", "target/tracked", "tmp/source"} {
		writeIntegrationTestFile(t, h.Path, p, "keep")
	}
	integrationTestGit(t, h.Path, "add", "-f", "target/tracked")
	bad := h
	bad.OwnerRunID = "foreign"
	if _, err := StripWorktreeArtifacts(bad); err == nil {
		t.Fatal("accepted foreign handle")
	}
	got, err := StripWorktreeArtifacts(h)
	if err != nil || got.StrippedAt == "" || !slices.Equal(got.StrippedArtifacts, []string{"dist", "node_modules"}) {
		t.Fatal(got, err)
	}
	for _, p := range got.StrippedArtifacts {
		if _, err := os.Lstat(filepath.Join(h.Path, p)); !os.IsNotExist(err) {
			t.Fatal(p, err)
		}
	}
	for _, p := range []string{"src/new.go", ".env.local", "build/.env.local", "target/tracked", "tmp/source"} {
		assertIntegrationTestFile(t, h.Path, p, "keep")
	}
	assertIntegrationTestFile(t, repo, "node_modules/pkg", "keep")
}

func TestCacheSetupEnv(t *testing.T) {
	repo, h := cacheFixture(t, "node_modules\n")
	primary, err := ResolvePrimaryWorktree(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{repo, h.Path} {
		writeIntegrationTestFile(t, root, "package.json", "{}")
		writeIntegrationTestFile(t, root, "yarn.lock", "lock")
	}
	writeIntegrationTestFile(t, repo, "node_modules/pkg", "keep")
	writeIntegrationTestFile(t, h.Path, "Cargo.toml", "")
	writeIntegrationTestFile(t, h.Path, ".jtao/worktree-setup.sh", `printf '%s|%s' "$JTAO_PRIMARY_WORKTREE" "$CARGO_TARGET_DIR" > actual`)
	for _, tc := range []struct {
		override, want string
		disabled       bool
	}{{"", filepath.Join(primary, "target"), false}, {"custom", "custom", false}, {"", "", true}} {
		if tc.disabled {
			writeIntegrationTestFile(t, filepath.Dir(os.Getenv("JTAO_CONFIG_PATH")), "config.json", `{"worktree":{"sharedCacheEnabled":false}}`)
		}
		env := []string{"HOME=" + repo}
		if tc.override != "" {
			env = append(env, "CARGO_TARGET_DIR="+tc.override)
		}
		if _, err := RunWorktreeSetup(t.Context(), h.Path, "codex", env, 0); err != nil {
			t.Fatal(err)
		}
		assertIntegrationTestFile(t, h.Path, "actual", primary+"|"+tc.want)
		turn := buildTurnEnv(h.Path, env, configfile.ExecutionConfig{})
		if envLookup(turn, "CARGO_TARGET_DIR") != tc.want || envLookup(turn, "JTAO_PRIMARY_WORKTREE") != primary {
			t.Fatal("unexpected turn environment")
		}
		if _, err := os.Lstat(filepath.Join(h.Path, "node_modules")); !os.IsNotExist(err) {
			t.Fatal("linked despite setup script")
		}
	}
}
