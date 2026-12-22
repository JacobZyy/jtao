package ui

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/deploy"
)

func deployServer(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("JTAO_STATE_DIR", filepath.Join(home, "state"))
	t.Setenv("JTAO_CONFIG_PATH", filepath.Join(home, "config.json"))
	s := &Server{
		PollInterval:      30 * time.Millisecond,
		ResolveWorkspaces: func() ([]string, error) { return nil, nil },
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts.URL
}

func deployRequest(t *testing.T, method, url, body string, want int, result any) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "tauri://localhost")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != want || !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("%s %s returned %d, want %d: %s", method, url, res.StatusCode, want, data)
	}
	if want >= 400 {
		var got struct{ Error string }
		if err := json.Unmarshal(data, &got); err != nil || got.Error == "" {
			t.Fatalf("missing JSON error: %s", data)
		}
	}
	if result != nil {
		if err := json.Unmarshal(data, result); err != nil {
			t.Fatalf("decode %s: %v", data, err)
		}
	}
}

func TestDeployConfigAndValidation(t *testing.T) {
	base := deployServer(t)
	const empty = `{"deployTargets":[]}`
	config := base + "/api/deploy/config"
	install := base + "/api/deploy/install"
	restart := base + "/api/deploy/restart"
	status := base + "/api/deploy/status"
	var cfg deployConfig
	deployRequest(t, "GET", config, "", 200, &cfg)
	if cfg.DeployTargets == nil || len(cfg.DeployTargets) != 0 {
		t.Fatalf("expected empty target list, got %#v", cfg)
	}
	var overview map[string]any
	deployRequest(t, "GET", base+"/api/overview", "", 200, &overview)
	if _, present := overview["deployTargets"]; present {
		t.Fatal("overview included empty deployTargets")
	}

	path := os.Getenv("JTAO_CONFIG_PATH")
	if err := os.WriteFile(path, []byte(`{"other":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const target = `{"id":"demo","kind":"binary","workspacePath":"~","detect":{"strategy":"symlink_commit_dir","path":"bin/demo"}}`
	const valid = `{"deployTargets":[` + target + `]}`
	deployRequest(t, "POST", config, valid, 200, &cfg)
	if len(cfg.DeployTargets) != 1 || cfg.DeployTargets[0].ID != "demo" {
		t.Fatalf("config response: %+v", cfg)
	}
	cfg = deployConfig{}
	deployRequest(t, "GET", config, "", 200, &cfg)
	if len(cfg.DeployTargets) != 1 || cfg.DeployTargets[0].WorkspacePath != "~" || cfg.DeployTargets[0].Detect.Path != "bin/demo" {
		t.Fatalf("config did not round trip: %+v", cfg)
	}
	before, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(before), `"other": true`) {
		t.Fatalf("lost unrelated settings: %s, %v", before, err)
	}

	for _, body := range []string{
		"{", "{}", "null", `{"deployTargets":null}`, empty + empty,
		`{"deployTargets":[` + target + "," + target + "]}",
		strings.Replace(valid, `"demo"`, `"../demo"`, 1),
		strings.Replace(valid, `"~"`, `"relative"`, 1),
		strings.Replace(valid, `"~"`, `"~/absent"`, 1),
		strings.Replace(valid, `"~"`, `"~/config.json"`, 1),
		strings.Replace(valid, "bin/demo", "", 1),
		strings.Replace(valid, "bin/demo", `bin/\u0000demo`, 1),
		strings.Replace(valid, "symlink_commit_dir", "command", 1),
		strings.Replace(valid, `"detect":`, `"actions":{"restartMode":"command"},"detect":`, 1),
		strings.Replace(valid, `"detect":`, `"actions":{"installCommand":" "},"detect":`, 1),
		strings.Replace(valid, `"detect":`, `"actions":{"installCommand":"echo\u0000x"},"detect":`, 1),
	} {
		deployRequest(t, "POST", config, body, 400, nil)
	}
	for _, endpoint := range []string{install, restart} {
		for _, body := range []string{
			"{", "{}", `{"targetId":" "}`, `{"targetId":"../demo"}`,
			`{"targetId":"demo","command":"echo bad"}`, `{"targetId":"demo"} {}`,
			`{"targetId":"demo"}`, // Neither action is configured.
		} {
			deployRequest(t, "POST", endpoint, body, 400, nil)
		}
		deployRequest(t, "POST", endpoint, `{"targetId":"missing"}`, 404, nil)
		deployRequest(t, "GET", endpoint, "", 405, nil)
	}
	deployRequest(t, "POST", status, "{}", 405, nil)
	deployRequest(t, "PUT", config, empty, 405, nil)
	for _, header := range []string{"Origin", "Host"} {
		req, _ := http.NewRequest("POST", config, strings.NewReader(empty))
		if header == "Origin" {
			req.Header.Set(header, "https://outside.example")
		} else {
			req.Host = "outside.example"
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("accepted external %s: %d", header, res.StatusCode)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before) {
		t.Fatalf("rejected request changed config: %s, %v", after, err)
	}
	deployRequest(t, "POST", config, empty, 200, nil)
	deployRequest(t, "GET", config, "", 200, &cfg)
	if len(cfg.DeployTargets) != 0 {
		t.Fatalf("target still present: %+v", cfg)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	deployRequest(t, "GET", status, "", 500, nil)
	deployRequest(t, "GET", config, "", 500, nil)
	deployRequest(t, "GET", base+"/api/overview", "", 200, nil)
}

func deployFixture(t *testing.T) deploy.DeployTargetConfig {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_COMMITTER_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.invalid", "GIT_COMMITTER_EMAIL=test@example.invalid")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s, %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	old := git("commit-tree", git("mktree"), "-m", "Old version")
	git("update-ref", "HEAD", git("commit-tree", git("mktree"), "-p", old, "-m", "New version"))
	path := filepath.Join(dir, "tool")
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	return deploy.DeployTargetConfig{
		ID: "demo", Kind: "binary", WorkspacePath: dir,
		Detect: deploy.DetectConfig{Strategy: deploy.StrategyCommand, Command: "cat tool", Path: "tool"},
		Actions: deploy.ActionsConfig{
			InstallCommand: `echo building
				while [ ! -f proceed ]; do sleep 0.02; done
				echo packaging
				while [ ! -f finish ]; do sleep 0.02; done
				git rev-parse HEAD > tool`,
			RestartMode: deploy.RestartCommand, RestartCommand: "echo failed >&2; exit 7", TimeoutSec: 5,
		},
	}
}

func TestDeployJobsStatusOverviewAndSSE(t *testing.T) {
	base := deployServer(t)
	target := deployFixture(t)
	config, err := json.Marshal(deployConfig{[]deploy.DeployTargetConfig{target}})
	if err != nil {
		t.Fatal(err)
	}
	deployRequest(t, "POST", base+"/api/deploy/config", string(config), 200, nil)
	for _, path := range []string{"/api/deploy/status", "/api/overview"} {
		var snap OverviewSnapshot
		deployRequest(t, "GET", base+path, "", 200, &snap)
		if len(snap.DeployTargets) != 1 || snap.DeployTargets[0].SyncState != deploy.SyncOutdated ||
			snap.DeployTargets[0].PendingCount != 1 || !snap.DeployTargets[0].CanInstall || !snap.DeployTargets[0].CanRestart {
			t.Fatalf("%s: %+v", path, snap.DeployTargets)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/api/events", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	reader := bufio.NewReader(res.Body)
	waitFor := func(state, tail string) deploy.TargetStatus {
		t.Helper()
		var snap OverviewSnapshot
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("waiting for %s %q: %v, last snapshot %+v", state, tail, err, snap.DeployTargets)
			}
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			if err := json.Unmarshal([]byte(data), &snap); err != nil || len(snap.DeployTargets) != 1 {
				t.Fatalf("invalid overview: %s, %v", data, err)
			}
			s := snap.DeployTargets[0]
			if s.SyncState == state && (tail == "" || s.ActiveJob != nil && s.ActiveJob.LogTail == tail) {
				return s
			}
		}
	}
	initial := waitFor(deploy.SyncOutdated, "")
	const action = `{"targetId":"demo"}`
	deployRequest(t, "POST", base+"/api/deploy/install", `{"targetId":"demo","command":"echo override"}`, 400, nil)
	var job deploy.DeployJob
	deployRequest(t, "POST", base+"/api/deploy/install", action, 202, &job)
	if job.JobID == "" || job.Status != deploy.JobRunning || job.Action != "install" {
		t.Fatalf("start: %+v", job)
	}
	busy := waitFor(deploy.SyncRunning, "building\n")
	if busy.ActiveJob.JobID != job.JobID || busy.CanInstall || busy.CanRestart {
		t.Fatalf("running: %+v", busy)
	}
	deployRequest(t, "POST", base+"/api/deploy/restart", action, 409, nil)
	var snap OverviewSnapshot
	deployRequest(t, "GET", base+"/api/deploy/status", "", 200, &snap)
	if len(snap.DeployTargets) != 1 || snap.DeployTargets[0].ActiveJob == nil ||
		snap.DeployTargets[0].ActiveJob.JobID != job.JobID || snap.DeployTargets[0].SyncState != deploy.SyncRunning {
		t.Fatalf("live status: %+v", snap.DeployTargets)
	}
	if err := os.WriteFile(filepath.Join(target.WorkspacePath, "proceed"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(deploy.SyncRunning, "building\npackaging\n")
	if err := os.WriteFile(filepath.Join(target.WorkspacePath, "finish"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	done := waitFor(deploy.SyncSynced, "building\npackaging\n")
	if done.ActiveJob.Status != deploy.JobSucceeded || done.ActiveJob.JobID != job.JobID ||
		done.InstalledCommit != initial.HeadCommit || done.PendingCount != 0 {
		t.Fatalf("installed: %+v", done)
	}
	deployRequest(t, "POST", base+"/api/deploy/restart", action, 202, &job)
	failed := waitFor(deploy.SyncFailed, "failed\n")
	if failed.ActiveJob.JobID != job.JobID || failed.ActiveJob.Action != "restart" ||
		failed.ActiveJob.Status != deploy.JobFailed || !strings.Contains(failed.ActiveJob.Error, "exit status 7") {
		t.Fatalf("failed: %+v", failed)
	}
}

func TestDeployOverviewDoesNotWaitForSlowDetector(t *testing.T) {
	base := deployServer(t)
	fast := deployFixture(t)
	slow := fast
	slow.ID = "slow"
	slow.Detect = deploy.DetectConfig{Strategy: deploy.StrategyCommand,
		Command: `echo probe >> probes; while [ ! -f release ]; do sleep 0.02; done; git rev-parse HEAD`}
	if err := deploy.SaveTargets([]deploy.DeployTargetConfig{slow, fast}); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	for range 2 {
		var snap OverviewSnapshot
		deployRequest(t, "GET", base+"/api/overview", "", 200, &snap)
		if len(snap.DeployTargets) != 2 || snap.DeployTargets[0].ID != slow.ID ||
			snap.DeployTargets[0].SyncState != deploy.SyncUnknown || snap.DeployTargets[0].Error != "" ||
			snap.DeployTargets[1].SyncState != deploy.SyncOutdated {
			t.Fatalf("unexpected partial results: %+v", snap.DeployTargets)
		}
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("overview blocked by slow detector for %s", elapsed)
	}
	if err := os.WriteFile(filepath.Join(slow.WorkspacePath, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for {
		var snap OverviewSnapshot
		deployRequest(t, "GET", base+"/api/overview", "", 200, &snap)
		if len(snap.DeployTargets) == 2 && snap.DeployTargets[0].SyncState == deploy.SyncSynced {
			break
		}
		if time.Since(start) >= 3*time.Second {
			t.Fatalf("missing completed probe: %+v", snap.DeployTargets)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if data, err := os.ReadFile(filepath.Join(slow.WorkspacePath, "probes")); err != nil || string(data) != "probe\n" {
		t.Fatalf("duplicate probes: %q, %v", data, err)
	}
}
