package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestProcessIdentityMatchesCurrentAndRejectsRecycledIdentity(t *testing.T) {
	pid := os.Getpid()
	id, alive, err := ProcessIdentity(pid)
	if err != nil {
		t.Fatalf("ProcessIdentity(%d) failed: %v", pid, err)
	}
	if !alive {
		t.Fatalf("expected current process %d to be alive", pid)
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if id == "" {
			t.Fatalf("expected non-empty creation identity on %s", runtime.GOOS)
		}
		if IsProcessOwnerAlive(pid, "1:000000") {
			t.Fatalf("expected mismatched identity to be treated as recycled/dead PID")
		}
	}
	if !IsProcessOwnerAlive(pid, id) {
		t.Fatalf("expected matching identity to report alive")
	}
	if !IsProcessOwnerAlive(pid, "") {
		t.Fatalf("expected empty legacy identity to still report live PID alive")
	}
}

func TestProcessIdentityDetectsZombieProcess(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("zombie state inspection requires darwin or linux")
	}

	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start true: %v", err)
	}
	defer func() { _ = cmd.Wait() }()

	pid := cmd.Process.Pid
	obs, err := openExitObserver(pid)
	if err != nil {
		t.Fatalf("openExitObserver(%d): %v", pid, err)
	}
	defer obs.Close()

	// Wait for the child to exit WITHOUT reaping it via cmd.Wait(), pinning it as a zombie.
	if err := obs.Wait(); err != nil {
		t.Fatalf("obs.Wait(): %v", err)
	}

	// Confirm naive kill(pid, 0) still succeeds on the unreaped zombie, proving why
	// ProcessIdentity's zombie check is necessary.
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("expected zombie pid %d to still answer kill(0), got %v", pid, err)
	}

	_, alive, err := ProcessIdentity(pid)
	if err != nil {
		t.Fatalf("ProcessIdentity(%d) on zombie: %v", pid, err)
	}
	if alive {
		t.Fatalf("expected zombie pid %d to report alive=false", pid)
	}
	if IsProcessOwnerAlive(pid, "") {
		t.Fatalf("expected IsProcessOwnerAlive on zombie pid %d to return false", pid)
	}
}

func TestExecProcessGroupCleansOrphanOnNormalExit(t *testing.T) {
	ctx := context.Background()
	start := time.Now()
	// Root shell prints "done" and exits 0 immediately while spawning a detached-stdio
	// background sleeper in the same process group.
	res := ExecProcessGroup(ctx, "sh", []string{"-c", "sleep 30 >/dev/null 2>&1 & echo done"}, t.TempDir(), nil, 5*time.Second)
	if res.Err != nil || res.ExitCode != 0 {
		t.Fatalf("expected clean exit 0, got %+v", res)
	}
	if res.TimedOut || res.Aborted {
		t.Fatalf("expected normal completion without timeout/abort, got %+v", res)
	}
	if strings.TrimSpace(res.Stdout) != "done" {
		t.Fatalf("expected stdout 'done', got %q", res.Stdout)
	}
	if res.TreeAlive {
		t.Fatalf("expected orphan process group to be cleaned up, got TreeAlive=true: %+v", res)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("expected prompt orphan cleanup, took %v", elapsed)
	}
}

func TestExecProcessGroupEscalatesStubbornOrphanIgnoringSigterm(t *testing.T) {
	ctx := context.Background()
	start := time.Now()
	// Grandchild traps SIGTERM and inherits stdout pipe; ExecProcessGroup must detect
	// root exit via kqueue/pidfd and escalate to SIGKILL instead of hanging for 30s.
	res := ExecProcessGroup(ctx, "sh", []string{"-c", "trap '' TERM; sleep 30 &"}, t.TempDir(), nil, 5*time.Second)
	if res.Err != nil || res.ExitCode != 0 {
		t.Fatalf("expected root exit 0 after orphan escalation, got %+v", res)
	}
	if res.TimedOut || res.Aborted {
		t.Fatalf("expected normal root exit, got %+v", res)
	}
	if !res.KillEscalated {
		t.Fatalf("expected SIGKILL escalation for SIGTERM-ignoring orphan, got %+v", res)
	}
	if res.TreeAlive {
		t.Fatalf("expected TreeAlive=false after SIGKILL escalation, got %+v", res)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("expected escalation well before 30s sleep, took %v", elapsed)
	}
}

func TestExecProcessGroupConcurrentCallsDoNotStealExitStatuses(t *testing.T) {
	ctx := context.Background()
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for code := 0; code < workers; code++ {
		wg.Add(1)
		go func(expected int) {
			defer wg.Done()
			res := ExecProcessGroup(ctx, "sh", []string{"-c", fmt.Sprintf("echo code=%d; exit %d", expected, expected)}, t.TempDir(), nil, 5*time.Second)
			if res.ExitCode != expected {
				errs <- fmt.Errorf("expected exit code %d, got %d (err=%v)", expected, res.ExitCode, res.Err)
				return
			}
			wantOut := fmt.Sprintf("code=%d", expected)
			if strings.TrimSpace(res.Stdout) != wantOut {
				errs <- fmt.Errorf("expected stdout %q, got %q", wantOut, res.Stdout)
			}
		}(code)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
