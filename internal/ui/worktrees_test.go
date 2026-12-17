package ui

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
)

func TestWorktreeEndpoints(t *testing.T) {
	s := &Server{ResolveWorkspaces: func() ([]string, error) { return nil, nil }}
	handler := s.Handler()
	call := func(method, path, body string, status int) string {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		if rec.Code != status {
			t.Fatalf("%s %d: %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	const health = "/api/worktrees/health"
	const prune = "/api/worktrees/prune"
	call("POST", health, "", 405)
	call("GET", prune, "", 405)
	for _, bad := range []string{"null", "{}", `{"allWorkspaces":false}`, "{} {}", `{"unknown":true}`, `{"workspacePath":"/unknown"}`} {
		call("POST", prune, bad, 400)
	}
	var report runner.WorktreeHealth
	deadline := time.Now().Add(time.Second)
	for {
		if err := json.Unmarshal([]byte(call("GET", health, "", 200)), &report); err != nil {
			t.Fatal(err)
		}
		if !report.Refreshing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pending")
		}
		time.Sleep(time.Millisecond)
	}
	var snap OverviewSnapshot
	if err := json.Unmarshal([]byte(call("GET", "/api/overview", "", 200)), &snap); err != nil || report.ScannedAt.IsZero() || !report.ScannedAt.Equal(snap.WorktreeHealth.ScannedAt) {
		t.Fatal(err, snap.WorktreeHealth)
	}
	call("POST", prune, `{"allWorkspaces":true,"dryRun":true,"stripStale":true}`, 200)
	if len(s.snapshots.entries) != 0 || !s.health.Snapshot(nil).Refreshing {
		t.Fatal("stale cache")
	}
}
