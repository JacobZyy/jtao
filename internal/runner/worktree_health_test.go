package runner

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWorktreeHealthScan(t *testing.T) {
	for free, want := range map[uint64]string{4: "critical", 5: "warning", 15: "ok"} {
		if diskStatus(free, 100) != want {
			t.Fatal(free)
		}
	}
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
	report := ScanWorktreeHealth(t.Context(), []string{repo, repo})
	if report.WorktreeCount != 1 || report.WorktreeBytes < 5 || report.TotalBytes == 0 || len(report.Errors) > 0 {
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
