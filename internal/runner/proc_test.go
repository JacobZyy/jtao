package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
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

func TestExecProcessGroupCleansDetachedDescendants(t *testing.T) {
	if !processTreeSupported {
		t.Skip("process tree inspection requires darwin or linux")
	}
	for _, mode := range []string{"exit", "timeout", "cancel", "shared-group"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ready := filepath.Join(t.TempDir(), "ready")
			group := "0"
			var peer *exec.Cmd
			if mode == "shared-group" {
				peer = exec.Command("sleep", "30")
				peer.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				if err := peer.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_ = peer.Process.Kill()
					_ = peer.Wait()
				})
				group = strconv.Itoa(peer.Process.Pid)
			}

			cmd := processTreeFixture(mode, ready, group)
			timeout := 10 * time.Second
			if mode == "timeout" {
				timeout = 2 * time.Second
			}
			done := make(chan ProcessResult, 1)
			go func() {
				done <- ExecProcessGroup(ctx, cmd.Path, cmd.Args[1:], filepath.Dir(ready), cmd.Env, timeout)
			}()

			pids, err := readFixturePIDs(ready)
			if err == nil {
				for _, pid := range pids {
					identity, alive, err := ProcessIdentity(pid)
					if err == nil && alive && identity != "" {
						t.Cleanup(func() {
							current, alive, err := ProcessIdentity(pid)
							if err == nil && alive && current == identity {
								_ = syscall.Kill(pid, syscall.SIGKILL)
							}
						})
					}
				}
			}
			if mode == "cancel" || mode == "shared-group" || err != nil {
				cancel()
			}
			result := <-done
			if err != nil {
				t.Fatalf("fixture did not start: %v, result: %+v", err, result)
			}
			for _, pid := range pids {
				_, alive, err := ProcessIdentity(pid)
				if err != nil || alive {
					t.Errorf("descendant %d still alive or unknown: alive=%t err=%v", pid, alive, err)
				}
			}
			if result.TimedOut != (mode == "timeout") || result.Aborted != (mode == "cancel" || mode == "shared-group") {
				t.Errorf("unexpected termination path: %+v", result)
			}
			if mode == "exit" && (result.Err != nil || result.ExitCode != 0 || result.Stdout != "root exited\n") {
				t.Errorf("expected a clean root exit and captured output: %+v", result)
			}
			if !result.KillEscalated || result.TreeAlive {
				t.Errorf("expected SIGKILL to clear the tree: %+v", result)
			}
			if peer != nil && !IsProcessOwnerAlive(peer.Process.Pid, "") {
				t.Errorf("unrelated process in a shared group was terminated: %d", peer.Process.Pid)
			}
		})
	}
}

func TestExecProcessGroupAssignsDistinctTokens(t *testing.T) {
	const supplied = processTokenPrefix + "caller"
	env := []string{supplied}
	seen := map[string]bool{"": true, "caller": true}
	for range 2 {
		result := ExecProcessGroup(t.Context(), "sh", []string{"-c", `printf '%s' "$JTAO_PROC_TOKEN"`}, t.TempDir(), env, time.Second)
		if result.Err != nil || seen[result.Stdout] {
			t.Fatalf("expected a fresh process token: %+v", result)
		}
		seen[result.Stdout] = true
	}
	if env[0] != supplied {
		t.Fatalf("caller environment changed: %q", env)
	}
}

func processTreeFixture(role, ready, group string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestProcessTreeFixture$", "--", role, ready, group)
	cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0")
	return cmd
}

func readFixturePIDs(ready string) ([2]int, error) {
	var pids [2]int
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, err := os.ReadFile(ready)
		if err == nil {
			_, err := fmt.Sscan(string(raw), &pids[0], &pids[1])
			return pids, err
		}
		if !os.IsNotExist(err) || time.Now().After(deadline) {
			return pids, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestProcessTreeFixture is executed as a subprocess so setsid does not affect
// the test runner or depend on a platform-specific setsid command.
func TestProcessTreeFixture(t *testing.T) {
	args := os.Args[1:]
	if len(args) != 5 || args[1] != "--" {
		return
	}
	role, ready, group := args[2], args[3], args[4]
	if role == "leaf" {
		signal.Ignore(syscall.SIGTERM)
		raw := fmt.Appendf(nil, "%d %d\n", os.Getppid(), os.Getpid())
		if err := os.WriteFile(ready+".tmp", raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(ready+".tmp", ready); err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Second)
		return
	}

	var child *exec.Cmd
	switch role {
	case "exit":
		child = processTreeFixture("orphan-session", ready, group)
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	case "timeout", "cancel":
		child = processTreeFixture("session", ready, group)
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		// Exercise ancestry-based cleanup with the run token removed.
		child.Env = []string{"GORACE=atexit_sleep_ms=0"}
	case "shared-group", "session", "orphan-session":
		pgid, err := strconv.Atoi(group)
		if err != nil {
			t.Fatal(err)
		}
		child = processTreeFixture("leaf", ready, group)
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	default:
		t.Fatalf("unknown fixture role %q", role)
	}
	if role != "timeout" {
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	if role == "orphan-session" {
		// The leaf is reparented before the root exits and keeps its stdout open.
		if _, err := readFixturePIDs(ready); err != nil {
			t.Fatal(err)
		}
		_ = child.Process.Release()
		os.Exit(0)
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	if role == "exit" {
		fmt.Println("root exited")
		os.Exit(0)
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
