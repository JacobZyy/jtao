package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/deploy"
)

func TestBuildVersion(t *testing.T) {
	settings := []debug.BuildSetting{
		{Key: "vcs.modified", Value: "true"},
		{Key: "vcs.revision", Value: "revision"},
	}
	if v := buildVersion("unknown", settings); v.Commit != "revision" || v.Modified == nil || !*v.Modified {
		t.Fatalf("VCS fallback: %+v", v)
	}
	if v := buildVersion("injected", settings); v.Commit != "injected" {
		t.Fatalf("linker override: %+v", v)
	}
	if v := buildVersion("", nil); v.Commit != "unknown" || v.Modified != nil {
		t.Fatalf("missing metadata: %+v", v)
	}
}

func TestVersionCommand(t *testing.T) {
	// Git hooks can export repository paths that override the working directory
	// for git, make and deploy probes alike. Only read the checkout under test.
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			t.Setenv(key, value)
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	dir := t.TempDir()
	t.Setenv("JTAO_STATE_DIR", dir)
	binary := filepath.Join(dir, "jtao")
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), name, args...)
		out, err := cmd.Output()
		if err != nil {
			if exit, ok := err.(*exec.ExitError); ok {
				t.Log(string(exit.Stderr))
			}
			t.Fatalf("%s %v: %v", name, args, err)
		}
		return string(out)
	}
	sha := strings.TrimSpace(run("git", "rev-parse", "HEAD"))
	run("make", "build", "BINARY="+binary)
	if plain := run(binary, "version"); plain != sha+"\n" {
		t.Fatalf("version = %q, want %s", plain, sha)
	}
	if flag := run(binary, "--version"); !strings.Contains(flag, sha) {
		t.Fatalf("unexpected --version: %q", flag)
	}
	var result versionInfo
	if err := json.Unmarshal([]byte(run(binary, "version", "--json")), &result); err != nil || result.Commit != sha || result.Modified != nil {
		t.Fatalf("JSON version: %v, %v", result, err)
	}

	t.Setenv("JTAO_TEST_BINARY", binary)
	status := deploy.EvaluateTarget(t.Context(), deploy.DeployTargetConfig{
		ID: "jtao", Label: "jtao", Kind: "binary", WorkspacePath: root,
		Detect: deploy.DetectConfig{Strategy: deploy.StrategyCommand, Command: `"$JTAO_TEST_BINARY" version`},
	}, nil)
	if status.Error != "" || status.InstalledCommit != sha || status.SyncState != deploy.SyncSynced {
		t.Fatalf("deploy detection: %+v", status)
	}
}
