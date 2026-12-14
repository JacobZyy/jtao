package deploy

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Keep all Git objects and refs inside a disposable repo. Deterministic
// committer times let mtime checks run without sleep or clock assumptions.
var firstCommitTime = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

func testGit(t *testing.T, dir string, when time.Time, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	stamp := when.Format(time.RFC3339)
	cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		"GIT_AUTHOR_DATE="+stamp, "GIT_COMMITTER_DATE="+stamp)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func addRevision(t *testing.T, repo, parent string, index int) string {
	t.Helper()
	when := firstCommitTime.Add(time.Duration(index) * time.Hour)
	tree := testGit(t, repo, when, "mktree")
	args := []string{"commit-tree", tree, "-m", fmt.Sprintf("Revision %d", index)}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	hash := testGit(t, repo, when, args...)
	testGit(t, repo, when, "update-ref", "HEAD", hash)
	return hash
}

func testTarget(t *testing.T) (DeployTargetConfig, string) {
	t.Helper()
	home := isolate(t)
	repo := filepath.Join(home, "project space")
	testGit(t, home, firstCommitTime, "init", "-q", repo)
	return DeployTargetConfig{
		ID: "sample", Label: "Sample", WorkspacePath: repo, Kind: "binary",
		Detect: DetectConfig{Strategy: StrategyBinary, Path: "~/installed"},
	}, addRevision(t, repo, "", 0)
}

func setMtime(t *testing.T, path string, when time.Time) {
	t.Helper()
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

func TestSymlinkVersionAndPendingCommits(t *testing.T) {
	target, installed := testTarget(t)
	home := os.Getenv("HOME")
	dir := filepath.Join(home, "releases", installed, "bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "tool"), "installed")
	link := filepath.Join(home, "current")
	if err := os.Symlink(filepath.Join("releases", installed), link); err != nil {
		t.Fatal(err)
	}
	target.Kind = "app"
	target.Detect = DetectConfig{Strategy: StrategySymlink, Path: "~/current/bin/tool"}
	target.Actions = ActionsConfig{InstallCommand: "touch should-not-run", RestartMode: RestartManualApp}
	repo := target.WorkspacePath
	target.WorkspacePath = "~/project space"
	s := EvaluateTarget(t.Context(), target, nil)
	if s.SyncState != SyncSynced || s.HeadCommit != installed || s.HeadShortHash != installed[:8] ||
		s.InstalledCommit != installed || s.InstalledShortHash != installed[:8] || s.InstalledAt.IsZero() ||
		s.HeadSubject != "Revision 0" || !s.HeadCommittedAt.Equal(firstCommitTime) || s.DirtyWorktree ||
		!s.CanInstall || s.CanRestart || s.RestartMode != RestartManualApp || s.PendingCount != 0 {
		t.Fatalf("initial status: %+v", s)
	}

	head := installed
	for i := 1; i <= 12; i++ {
		head = addRevision(t, repo, head, i)
	}
	writeFile(t, filepath.Join(repo, "untracked"), "dirty")
	save(t, target)
	all, err := EvaluateAll(t.Context(), NewJobManager())
	if err != nil || len(all) != 1 {
		t.Fatalf("all: %+v, %v", all, err)
	}
	s = all[0]
	if s.SyncState != SyncOutdated || s.HeadCommit != head || s.InstalledCommit != installed ||
		s.PendingCount != 12 || len(s.PendingCommits) != 10 || !s.DirtyWorktree || s.ActiveJob != nil {
		t.Fatalf("outdated status: %+v", s)
	}
	if c := s.PendingCommits[0]; c.Hash != head || c.ShortHash != head[:8] ||
		c.Subject != "Revision 12" || !c.CommittedAt.Equal(firstCommitTime.Add(12*time.Hour)) ||
		s.PendingCommits[9].Subject != "Revision 3" {
		t.Fatalf("pending: %+v", s.PendingCommits)
	}
	if _, err := os.Stat(filepath.Join(repo, "should-not-run")); !os.IsNotExist(err) {
		t.Fatalf("status triggered installation: %v", err)
	}
	invalid := filepath.Join(home, "prefix"+head)
	if err := os.Mkdir(invalid, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(invalid, filepath.Join(home, "invalid")); err != nil {
		t.Fatal(err)
	}
	target.Detect.Path = "~/invalid"
	if got := EvaluateTarget(t.Context(), target, nil); got.SyncState != SyncUnknown || got.InstalledCommit != "" {
		t.Fatalf("partial SHA segment accepted: %+v", got)
	}
}

func TestPreexistingBinaryWithoutState(t *testing.T) {
	target, head := testTarget(t)
	latest := addRevision(t, target.WorkspacePath, head, 1)
	path := filepath.Join(os.Getenv("HOME"), "installed")
	s := EvaluateTarget(t.Context(), target, nil)
	if s.SyncState != SyncUnknown || s.Error == "" || s.HeadCommit != latest {
		t.Fatalf("missing artifact: %+v", s)
	}
	writeFile(t, path, "binary")
	stale := firstCommitTime.Add(10 * time.Minute)
	setMtime(t, path, stale)
	s = EvaluateTarget(t.Context(), target, nil)
	if s.SyncState != SyncOutdated || s.InstalledCommit != "" || !s.InstalledAt.Equal(stale) ||
		s.PendingCount != 1 || s.PendingCommits[0].Hash != latest {
		t.Fatalf("stale preexisting binary: %+v", s)
	}
	setMtime(t, path, firstCommitTime.Add(time.Hour))
	if s := EvaluateTarget(t.Context(), target, nil); s.SyncState != SyncSynced || s.InstalledCommit != "" || s.PendingCount != 0 {
		t.Fatalf("fresh preexisting binary: %+v", s)
	}
	if _, err := os.Stat(os.Getenv("JTAO_STATE_DIR")); !os.IsNotExist(err) {
		t.Fatalf("evaluation wrote runtime state: %v", err)
	}
}

func TestCommandDetectionAndTargetIsolation(t *testing.T) {
	target, installed := testTarget(t)
	latest := addRevision(t, target.WorkspacePath, installed, 1)
	writeFile(t, filepath.Join(target.WorkspacePath, "version"), "version: "+installed)
	target.Detect = DetectConfig{Strategy: StrategyCommand, Command: "cat version; echo stderr >&2"}
	s := EvaluateTarget(t.Context(), target, nil)
	if s.SyncState != SyncOutdated || s.InstalledCommit != installed || s.PendingCount != 1 || s.PendingCommits[0].Hash != latest {
		t.Fatalf("command status: %+v", s)
	}
	target.Detect.Command = "git rev-parse --short=8 HEAD"
	if s := EvaluateTarget(t.Context(), target, nil); s.SyncState != SyncSynced || s.InstalledCommit != latest {
		t.Fatalf("short SHA: %+v", s)
	}
	for _, cmd := range []string{"echo invalid", "git rev-parse HEAD; exit 3", "git rev-parse HEAD; printf '%010000d' 1"} {
		bad := target
		bad.ID, bad.Detect.Command = "bad", cmd
		save(t, bad, target)
		all, err := EvaluateAll(t.Context(), nil)
		if err != nil || len(all) != 2 || all[0].SyncState != SyncUnknown || all[0].Error == "" || all[1].SyncState != SyncSynced {
			t.Fatalf("isolated detection for %q: %+v, %v", cmd, all, err)
		}
	}
	target.Detect.Command, target.Actions.TimeoutSec = "sleep 30; git rev-parse HEAD", 1
	start := time.Now()
	s = EvaluateTarget(t.Context(), target, nil)
	if s.SyncState != SyncUnknown || !strings.Contains(s.Error, context.DeadlineExceeded.Error()) || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout: %+v after %s", s, time.Since(start))
	}
}

func TestProcessDetection(t *testing.T) {
	target, head := testTarget(t)
	target.Detect.ProcessMatch = "example-worker"
	path := filepath.Join(os.Getenv("HOME"), "installed")
	writeFile(t, path, "test")
	setMtime(t, path, firstCommitTime.Add(100*time.Millisecond))
	line := func(start time.Time, hash string) string {
		return "  123  " + start.Format(time.ANSIC) + " /releases/" + hash + "/example-worker --private-arg\n"
	}
	for _, tc := range []struct {
		name, ps, state string
	}{
		{"no match", "123 unrelated", SyncSynced},
		{"same second", line(firstCommitTime, head), SyncSynced},
		{"new process", line(firstCommitTime.Add(time.Hour), head), SyncSynced},
		{"older process", line(firstCommitTime.Add(-time.Hour), head), SyncRestartRequired},
		{"old release path", line(firstCommitTime.Add(time.Hour), strings.Repeat("a", 40)), SyncRestartRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := target.resolved()
			if err != nil {
				t.Fatal(err)
			}
			if err := recordInstall(resolved, head); err != nil {
				t.Fatal(err)
			}
			s := evaluate(t.Context(), target, nil, func() (string, error) { return tc.ps, nil })
			if s.SyncState != tc.state || s.RunningVersionStale != (tc.state == SyncRestartRequired) ||
				s.RunningDetail == "" || strings.Contains(s.RunningDetail, "private-arg") {
				t.Fatalf("process status: %+v", s)
			}
		})
	}
	// Also exercise the real platform's ps options, date format and locale.
	processes, err := processList(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for l := range strings.SplitSeq(processes, "\n") {
		fields := strings.Fields(l)
		if len(fields) >= 7 && fields[0] == strconv.Itoa(os.Getpid()) {
			if stale, _ := runningStatus(l, fields[6], installation{mtime: time.Now().Add(time.Hour)}); stale {
				return
			}
		}
	}
	t.Fatal("could not parse this test process from ps")
}
