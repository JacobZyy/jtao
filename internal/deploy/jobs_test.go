package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func waitJob(t *testing.T, m *JobManager, id, status string) DeployJob {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for {
		job := m.ActiveJob(id)
		if job == nil {
			t.Fatal("job disappeared")
		}
		if status == JobRunning && job.Status == JobRunning && job.LogTail != "" {
			return *job
		}
		if job.Status != JobRunning || time.Now().After(deadline) {
			if job.Status != status || job.FinishedAt.IsZero() {
				t.Fatalf("wanted %s, got %+v", status, job)
			}
			return *job
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAsyncJobsWithConcurrentTargets(t *testing.T) {
	target, head := testTarget(t)
	repo := target.WorkspacePath
	t.Setenv("JTAO_CONFIG_PATH", filepath.Join(os.Getenv("HOME"), "custom.json"))
	target.Actions = ActionsConfig{
		InstallCommand: `echo building >&2
			while [ ! -f proceed ]; do sleep 0.03; done
			printf '%020000d' 0
			printf installed > "$HOME/installed"
			echo done >&2`,
		RestartMode: RestartCommand, RestartCommand: "echo restarted > restarted; echo restarted", TimeoutSec: 5,
	}
	other := target
	other.ID = "second"
	other.Detect.Path = "relative"
	other.Actions.InstallCommand = "echo two > relative"
	save(t, target, other)
	manager := NewJobManager()
	if _, err := manager.Install("missing"); !errors.Is(err, ErrTargetNotFound) {
		t.Fatalf("unknown target: %v", err)
	}
	started, err := manager.Install(target.ID)
	if err != nil || started.JobID == "" || started.Status != JobRunning || started.Action != "install" ||
		started.StartedAt.IsZero() || !started.FinishedAt.IsZero() {
		t.Fatalf("start: %+v, %v", started, err)
	}
	if job := waitJob(t, manager, target.ID, JobRunning); job.LogTail != "building\n" {
		t.Fatalf("live output: %+v", job)
	}
	s := EvaluateTarget(t.Context(), target, manager)
	if s.SyncState != SyncRunning || s.CanInstall || s.CanRestart || s.ActiveJob.JobID != started.JobID {
		t.Fatalf("busy: %+v", s)
	}
	for _, m := range []*JobManager{manager, NewJobManager()} {
		if _, err := m.Install(target.ID); !errors.Is(err, ErrJobRunning) {
			t.Fatalf("concurrent install: %v", err)
		}
		if _, err := m.Restart(target.ID); !errors.Is(err, ErrJobRunning) {
			t.Fatalf("concurrent restart: %v", err)
		}
	}
	if _, err := manager.Install(other.ID); err != nil {
		t.Fatal(err)
	}
	waitJob(t, manager, other.ID, JobSucceeded)
	if got := readFile(t, filepath.Join(repo, "relative")); got != "two\n" {
		t.Fatalf("wrong command cwd: %q", got)
	}

	// Simulate HEAD moving while the first build is still in progress.
	next := addRevision(t, repo, head, 1)
	writeFile(t, filepath.Join(repo, "proceed"), "")
	job := waitJob(t, manager, target.ID, JobSucceeded)
	if job.JobID != started.JobID || job.Error != "" || len(job.LogTail) != logTailBytes ||
		!strings.HasSuffix(job.LogTail, "done\n") || strings.Contains(job.LogTail, "building") {
		t.Fatalf("completed %s, log length %d", job.Status, len(job.LogTail))
	}
	s = EvaluateTarget(t.Context(), target, manager)
	if s.SyncState != SyncOutdated || s.InstalledCommit != head || s.HeadCommit != next || s.PendingCount != 1 ||
		!s.CanRestart || !s.CanInstall || s.ActiveJob.Status != JobSucceeded {
		t.Fatalf("build recorded unbuilt HEAD: %+v", s)
	}
	if _, err := manager.Install(target.ID); err != nil {
		t.Fatal(err)
	}
	waitJob(t, manager, target.ID, JobSucceeded)
	if got := EvaluateTarget(t.Context(), target, NewJobManager()); got.SyncState != SyncSynced || got.InstalledCommit != next || got.InstalledAt.IsZero() {
		t.Fatalf("fresh install after manager recreation: %+v", got)
	}
	if got := EvaluateTarget(t.Context(), other, manager); got.InstalledCommit != head {
		t.Fatalf("lost concurrent target: %+v", got)
	}

	state := filepath.Join(os.Getenv("JTAO_STATE_DIR"), "deploy-state.json")
	before := readFile(t, state)
	if _, err := os.Stat(filepath.Join(repo, "restarted")); !os.IsNotExist(err) {
		t.Fatal("installer restarted automatically")
	}
	restart, err := manager.Restart(target.ID)
	if err != nil || restart.Action != "restart" || restart.JobID == started.JobID {
		t.Fatalf("restart: %+v, %v", restart, err)
	}
	waitJob(t, manager, target.ID, JobSucceeded)
	if readFile(t, filepath.Join(repo, "restarted")) != "restarted\n" || readFile(t, state) != before {
		t.Fatal("restart did not run in workspace or changed deploy record")
	}
	setMtime(t, filepath.Join(os.Getenv("HOME"), "installed"), firstCommitTime.Add(48*time.Hour))
	if got := EvaluateTarget(t.Context(), target, manager); got.SyncState != SyncUnknown || got.InstalledCommit != "" {
		t.Fatalf("trusted replaced artifact: %+v", got)
	}
}

func TestFailedAndTimedOutJobs(t *testing.T) {
	target, _ := testTarget(t)
	target.Actions = ActionsConfig{
		InstallCommand: "echo broken >&2; exit 7",
		RestartMode:    RestartCommand, RestartCommand: "sleep 30; echo late", TimeoutSec: 1,
	}
	save(t, target)
	manager := NewJobManager()
	if _, err := manager.Install(target.ID); err != nil {
		t.Fatal(err)
	}
	failed := waitJob(t, manager, target.ID, JobFailed)
	if failed.LogTail != "broken\n" || !strings.Contains(failed.Error, "exit status 7") {
		t.Fatalf("failed job: %+v", failed)
	}
	s := EvaluateTarget(t.Context(), target, manager)
	if s.SyncState != SyncFailed || s.ActiveJob.JobID != failed.JobID || !s.CanInstall || !s.CanRestart {
		t.Fatalf("retry status: %+v", s)
	}
	if _, err := manager.Restart(target.ID); err != nil {
		t.Fatal(err)
	}
	timeout := waitJob(t, manager, target.ID, JobFailed)
	if !strings.Contains(timeout.Error, "timed out") || timeout.LogTail != "" {
		t.Fatalf("timeout: %+v", timeout)
	}
	target.Actions.InstallCommand = "true"
	save(t, target)
	if _, err := manager.Install(target.ID); err != nil {
		t.Fatal(err)
	}
	if got := waitJob(t, manager, target.ID, JobFailed); !strings.Contains(got.Error, "stat installed artifact") {
		t.Fatalf("missing output: %+v", got)
	}
	path, err := statePath()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("failed job created state: %v", err)
	}
}

func TestRestartModesAndCommandOnlyInstallation(t *testing.T) {
	target, head := testTarget(t)
	previous, err := target.resolved()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, previous.Detect.Path, "old artifact")
	if err := recordInstall(previous, head); err != nil {
		t.Fatal(err)
	}
	target.Detect = DetectConfig{Strategy: StrategyCommand, Command: "git rev-parse HEAD"}
	manager := NewJobManager()
	for _, mode := range []string{"", RestartNone, RestartManualApp} {
		target.Actions = ActionsConfig{RestartMode: mode, RestartCommand: "exit 9"}
		save(t, target)
		if s := EvaluateTarget(t.Context(), target, manager); s.CanRestart || s.CanInstall {
			t.Fatalf("unexpected actions: %+v", s)
		}
		if _, err := manager.Restart(target.ID); !errors.Is(err, ErrActionUnavailable) {
			t.Fatalf("mode %q: %v", mode, err)
		}
		if _, err := manager.Install(target.ID); !errors.Is(err, ErrActionUnavailable) {
			t.Fatalf("empty install: %v", err)
		}
	}
	target.Actions = ActionsConfig{InstallCommand: "echo done"}
	save(t, target)
	if _, err := manager.Install(target.ID); err != nil {
		t.Fatal(err)
	}
	waitJob(t, manager, target.ID, JobSucceeded)
	if s := EvaluateTarget(t.Context(), target, manager); s.InstalledAt.IsZero() || s.InstalledCommit != head {
		t.Fatalf("command install: %+v", s)
	}
	if record, err := readRecord(target.ID); err != nil || record.ArtifactMtime != nil {
		t.Fatalf("command install retained old artifact mtime: %+v, %v", record, err)
	}
	for _, mode := range []string{RestartJtaoSelf, RestartT3Bridge} {
		target.Actions = ActionsConfig{RestartMode: mode}
		save(t, target)
		manager := NewJobManager()
		if _, err := manager.Restart(target.ID); !errors.Is(err, ErrActionUnavailable) {
			t.Fatalf("missing handler %q: %v", mode, err)
		}
		hook := func(ctx context.Context, c DeployTargetConfig, log io.Writer) error {
			fmt.Fprint(log, c.Actions.RestartMode)
			return ctx.Err()
		}
		if mode == RestartJtaoSelf {
			manager.RestartSelf = hook
		} else {
			manager.RestartBridge = hook
		}
		if !EvaluateTarget(t.Context(), target, manager).CanRestart {
			t.Fatalf("disabled hook %q", mode)
		}
		if _, err := manager.Restart(target.ID); err != nil {
			t.Fatal(err)
		}
		if job := waitJob(t, manager, target.ID, JobSucceeded); job.LogTail != mode {
			t.Fatalf("restart hook %q: %+v", mode, job)
		}
	}
}

func TestShutdownDrainsFileBackedJob(t *testing.T) {
	target, _ := testTarget(t)
	target.ID = "test-target"
	target.Actions = ActionsConfig{RestartMode: RestartCommand, RestartCommand: `
		test -f /dev/fd/1 && test -f /dev/fd/2 || exit 1
		trap 'sleep 0.1; echo cleaned >&2; exit 0' TERM
		echo ready
		while :; do sleep 1; done`, TimeoutSec: 15}
	save(t, target)
	dir := filepath.Join(os.Getenv("JTAO_STATE_DIR"), "deploy-logs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, target.ID+"-old.log")
	writeFile(t, old, "old")
	setMtime(t, old, time.Now().Add(-8*24*time.Hour))
	var m JobManager
	job, err := m.Restart(target.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, &m, target.ID, JobRunning)
	path := filepath.Join(dir, target.ID+"-"+job.JobID+".log")
	if got := readFile(t, path); got != "ready\n" {
		t.Fatalf("live log %q", got)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old log retained: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := m.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	got := m.ActiveJob(target.ID)
	if got.Status != JobFailed || got.Error != context.Canceled.Error() ||
		!strings.HasSuffix(got.LogTail, "cleaned\n") || got.LogTail != readFile(t, path) {
		t.Fatalf("drained job: %+v", got)
	}
	if _, err := m.Restart(target.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("restart after shutdown: %v", err)
	}
}

func TestShutdownDeadlineAndRetry(t *testing.T) {
	target, _ := testTarget(t)
	target.Actions = ActionsConfig{RestartMode: RestartJtaoSelf}
	save(t, target)
	release := make(chan struct{})
	m := NewJobManager()
	m.RestartSelf = func(ctx context.Context, _ DeployTargetConfig, log io.Writer) error {
		fmt.Fprintln(log, "ready")
		<-ctx.Done()
		<-release
		return ctx.Err()
	}
	if _, err := m.Restart(target.ID); err != nil {
		t.Fatal(err)
	}
	waitJob(t, m, target.ID, JobRunning)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	err := m.Shutdown(ctx)
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown: %v", err)
	}
	retry, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if err := m.Shutdown(retry); err != nil {
		t.Fatal(err)
	}
}
