package runner

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDiskStatus(t *testing.T) {
	const gib = 1 << 30
	for _, tc := range []struct {
		free, total uint64
		want        string
	}{
		{0, 0, "unknown"},
		{4, 100, "critical"},
		{5, 100, "warning"},
		{15, 100, "ok"},
		{12, 460, "critical"},
		{15, 460, "warning"},
		{18, 460, "warning"},
		{35, 460, "warning"},
		{40, 460, "ok"},
		{68, 460, "ok"},
	} {
		if got := diskStatus(tc.free*gib, tc.total*gib); got != tc.want {
			t.Errorf("%d GiB free of %d GiB: got %s, want %s", tc.free, tc.total, got, tc.want)
		}
	}
}

func TestWorktreeHealthScan(t *testing.T) {
	repo, h := cacheFixture(t, "dist/\n")
	dir := filepath.Join(h.Path, "dist")
	writeIntegrationTestFile(t, dir, "a", "hello")
	if err := os.Link(filepath.Join(dir, "a"), filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if size, err := WorktreeSize(t.Context(), dir); err != nil || size != 5 {
		t.Fatal(size, err)
	}
	scratch := t.TempDir()
	report := ScanWorktreeHealth(t.Context(), []string{
		"", "  ", scratch, filepath.Join(scratch, "missing"), repo + "/.", repo, repo,
	})
	if report.WorktreeCount != 1 || report.Worktrees[0].WorkspacePath != repo ||
		report.WorktreeBytes < 5 || report.TotalBytes == 0 || len(report.Errors) > 0 {
		t.Fatalf("%+v", report)
	}
}

func TestWorktreeHealthSnapshot(t *testing.T) {
	var monitor WorktreeHealthMonitor
	start := time.Now()
	if first := monitor.Snapshot(nil); !first.Refreshing || time.Since(start) > 150*time.Millisecond {
		t.Fatal(first)
	}
	for monitor.Snapshot(nil).Refreshing {
		if time.Since(start) > time.Second {
			t.Fatal("scan timed out")
		}
		time.Sleep(time.Millisecond)
	}
	cached := monitor.Snapshot(nil)
	if cached.ScannedAt.IsZero() || monitor.Snapshot(nil).ScannedAt != cached.ScannedAt {
		t.Fatal(cached)
	}
	monitor.Invalidate()
	if !monitor.Snapshot(nil).Refreshing {
		t.Fatal("missing refresh")
	}
}
