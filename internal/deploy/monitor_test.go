package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"time"
)

func TestMonitorRefreshAndConfigChange(t *testing.T) {
	target, head := testTarget(t)
	target.Detect = DetectConfig{Strategy: StrategyCommand,
		Command: `while [ -f wait ] && [ ! -f release ]; do sleep 0.02; done; git rev-parse HEAD`}
	save(t, target)
	var monitor Monitor
	snapshot := func(maxAge time.Duration) TargetStatus {
		t.Helper()
		result, err := monitor.Snapshot(t.Context(), maxAge)
		if err != nil || len(result) != 1 {
			t.Fatalf("snapshot: %+v, %v", result, err)
		}
		return result[0]
	}
	if initial := snapshot(time.Hour); initial.HeadCommit != head || initial.SyncState != SyncSynced {
		t.Fatalf("initial: %+v", initial)
	}
	next := addRevision(t, target.WorkspacePath, head, 1)
	writeFile(t, filepath.Join(target.WorkspacePath, "wait"), "")
	if stale := snapshot(time.Nanosecond); stale.HeadCommit != head || stale.SyncState != SyncSynced {
		t.Fatalf("lost last result during refresh: %+v", stale)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if partial, err := monitor.Snapshot(ctx, 0); !errors.Is(err, context.Canceled) ||
		len(partial) != 1 || partial[0].HeadCommit != head {
		t.Fatalf("cancelled waiter: %+v, %v", partial, err)
	}
	writeFile(t, filepath.Join(target.WorkspacePath, "release"), "")
	if fresh := snapshot(0); fresh.HeadCommit != next || fresh.SyncState != SyncSynced {
		t.Fatalf("refresh: %+v", fresh)
	}
	target.Detect.Command = "echo " + head
	save(t, target)
	if changed := snapshot(time.Hour); changed.SyncState != SyncOutdated || changed.InstalledCommit != head {
		t.Fatalf("ignored configuration change: %+v", changed)
	}
}

func TestMonitorForegroundJobCancellation(t *testing.T) {
	target, _ := testTarget(t)
	target.Actions.RestartMode = RestartJtaoSelf
	save(t, target)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var monitor Monitor
	monitor.Jobs.RestartSelf = func(ctx context.Context, _ DeployTargetConfig, log io.Writer) error {
		fmt.Fprint(log, "restarting")
		statuses, err := monitor.Snapshot(ctx, 0)
		if err != nil || len(statuses) != 1 || statuses[0].SyncState != SyncRunning ||
			statuses[0].ActiveJob == nil || statuses[0].ActiveJob.LogTail != "restarting" {
			t.Fatalf("running: %+v, %v", statuses, err)
		}
		cancel()
		return ctx.Err()
	}
	job, err := monitor.Jobs.Run(ctx, target.ID, "restart")
	if !errors.Is(err, context.Canceled) || job.Status != JobFailed || job.LogTail != "restarting" {
		t.Fatalf("cancelled: %+v, %v", job, err)
	}
	if _, err := monitor.Jobs.Run(t.Context(), target.ID, "unknown"); !errors.Is(err, ErrActionUnavailable) {
		t.Fatalf("unexpected action: %v", err)
	}
}
