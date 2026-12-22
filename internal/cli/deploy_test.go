package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/deploy"
)

func TestDeployCommands(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	t.Setenv("JTAO_CONFIG_PATH", "")
	run := func(ctx context.Context, args ...string) (string, error) {
		var out bytes.Buffer
		cmd := NewRootCmd()
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"deploy"}, args...))
		err := cmd.ExecuteContext(ctx)
		return out.String(), err
	}
	ctx := t.Context()
	if out, err := run(ctx, "status", "--json"); err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("empty status: %q, %v", out, err)
	}
	for _, args := range [][]string{{"status", "extra"}, {"install"}, {"restart", "one", "two"}, {"install", " "}, {"restart", "unknown"}} {
		if _, err := run(ctx, args...); err == nil {
			t.Errorf("accepted deploy %v", args)
		}
	}

	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s, %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	head := git("commit-tree", git("mktree"), "-m", "Version")
	git("update-ref", "HEAD", head)
	target := deploy.DeployTargetConfig{
		ID: "tool", WorkspacePath: dir, Kind: "binary",
		Detect: deploy.DetectConfig{Strategy: deploy.StrategyCommand, Command: "git rev-parse HEAD", Path: "tool"},
		Actions: deploy.ActionsConfig{
			InstallCommand: "echo installed > tool; echo ready",
			RestartMode:    deploy.RestartCommand, RestartCommand: "cat tool > restarted; echo restarted",
		},
	}
	if err := deploy.SaveTargets([]deploy.DeployTargetConfig{target}); err != nil {
		t.Fatal(err)
	}
	out, err := run(ctx, "install", "tool", "--json")
	var job deploy.DeployJob
	if err != nil || json.Unmarshal([]byte(out), &job) != nil || job.Status != deploy.JobSucceeded ||
		job.FinishedAt.IsZero() || job.LogTail != "ready\n" {
		t.Fatalf("install: %s, %v", out, err)
	}
	out, err = run(ctx, "status", "--json")
	var statuses []deploy.TargetStatus
	if err != nil || json.Unmarshal([]byte(out), &statuses) != nil || len(statuses) != 1 ||
		statuses[0].InstalledCommit != head || statuses[0].SyncState != deploy.SyncSynced {
		t.Fatalf("status: %s, %v", out, err)
	}
	if out, err := run(ctx, "status"); err != nil || !strings.Contains(out, "tool [synced]") || !strings.Contains(out, head[:8]) {
		t.Fatalf("text status: %s, %v", out, err)
	}
	if out, err := run(ctx, "restart", "tool"); err != nil || !strings.Contains(out, "restart tool [succeeded]\nrestarted") {
		t.Fatalf("restart: %s, %v", out, err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "restarted")); err != nil || string(data) != "installed\n" {
		t.Fatalf("restart did not finish: %q, %v", data, err)
	}

	target.Actions.RestartCommand = "echo broken >&2; exit 9"
	if err := deploy.SaveTargets([]deploy.DeployTargetConfig{target}); err != nil {
		t.Fatal(err)
	}
	out, err = run(ctx, "restart", "tool", "--json")
	if err == nil || !strings.Contains(err.Error(), "exit status 9") || json.Unmarshal([]byte(out), &job) != nil ||
		job.Status != deploy.JobFailed || job.LogTail != "broken\n" {
		t.Fatalf("failed restart: %s, %v", out, err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := run(stopped, "restart", "tool"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled restart: %v", err)
	}
}
