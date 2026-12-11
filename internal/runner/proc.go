package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"time"
)

const (
	DefaultTurnTimeout   = 30 * time.Minute
	MinTurnTimeout       = 1 * time.Second
	MaxTurnTimeout       = 6 * time.Hour
	killGraceWindow      = 1500 * time.Millisecond
	orphanGraceWindow    = 200 * time.Millisecond
	killJoinDeadline     = 5 * time.Second
	groupPollInitBackoff = 2 * time.Millisecond
	groupPollMaxBackoff  = 25 * time.Millisecond
	processTokenPrefix   = "JTAO_PROC_TOKEN="
)

// ProcessResult captures full execution and termination telemetry for a managed process tree.
type ProcessResult struct {
	ExitCode      int
	TimedOut      bool
	Aborted       bool
	StartFailed   bool
	TreeAlive     bool
	KillEscalated bool
	ChildPID      int
	Stdout        string
	Stderr        string
	ElapsedMs     int64
	Err           error
}

// NormalizeTimeout clamps a turn timeout into [MinTurnTimeout, MaxTurnTimeout].
func NormalizeTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return DefaultTurnTimeout
	}
	if d < MinTurnTimeout {
		return MinTurnTimeout
	}
	if d > MaxTurnTimeout {
		return MaxTurnTimeout
	}
	return d
}

// ExecProcessGroup runs a command in its own process group and cleans up its
// descendants, including processes that leave the original group.
func ExecProcessGroup(ctx context.Context, command string, args []string, cwd string, env []string, timeout time.Duration) ProcessResult {
	start := time.Now()
	effectiveTimeout := timeout
	if effectiveTimeout <= 0 {
		effectiveTimeout = DefaultTurnTimeout
	}

	cmd := exec.Command(command, args...)
	cmd.Dir = cwd
	if len(env) == 0 {
		env = os.Environ()
	}
	token := processTokenPrefix + rand.Text()
	// os/exec takes the last value for duplicate environment keys.
	cmd.Env = append(slices.Clone(env), token)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	readOutput, err := startProcessWithOutput(cmd)
	if err != nil {
		return ProcessResult{
			ExitCode:    -1,
			StartFailed: true,
			ElapsedMs:   time.Since(start).Milliseconds(),
			Err:         fmt.Errorf("start %s: %w", command, err),
		}
	}

	timer := time.NewTimer(effectiveTimeout)
	defer timer.Stop()

	result := ProcessResult{ChildPID: cmd.Process.Pid}
	tree := processTree{root: result.ChildPID, token: []byte(token), known: make(map[int]uint64)}
	result.Err = waitProcessTree(ctx, cmd, &tree, timer.C, &result)
	stdout, stderr, outputErr := readOutput()
	result.Stdout, result.Stderr = stdout, stderr
	if result.Err == nil {
		result.Err = outputErr
	}
	if result.Err != nil {
		var exitErr *exec.ExitError
		if errors.As(result.Err, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
		} else {
			result.ExitCode = -1
		}
	}
	result.ElapsedMs = time.Since(start).Milliseconds()
	return result
}

// Own the output pipes so cmd.Wait only waits for the root. The orphan sweep
// can then run even when a detached process still has the write ends open.
func startProcessWithOutput(cmd *exec.Cmd) (func() (string, string, error), error) {
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer stdoutWriter.Close()
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		stdout.Close()
		return nil, err
	}
	defer stderrWriter.Close()
	cmd.Stdout, cmd.Stderr = stdoutWriter, stderrWriter
	if err := cmd.Start(); err != nil {
		stdout.Close()
		stderr.Close()
		return nil, err
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	done := make(chan error, 2)
	copyOutput := func(dst *bytes.Buffer, src *os.File) {
		_, err := io.Copy(dst, src)
		src.Close()
		done <- err
	}
	go copyOutput(&stdoutBuf, stdout)
	go copyOutput(&stderrBuf, stderr)

	return func() (string, string, error) {
		timer := time.NewTimer(killJoinDeadline)
		defer timer.Stop()
		var outputErr error
		for range 2 {
			select {
			case err := <-done:
				if outputErr == nil {
					outputErr = err
				}
			case <-timer.C:
				stdout.Close()
				stderr.Close()
				outputErr = exec.ErrWaitDelay
				<-done
			}
		}
		return stdoutBuf.String(), stderrBuf.String(), outputErr
	}, nil
}

func waitProcessTree(ctx context.Context, cmd *exec.Cmd, tree *processTree, timeout <-chan time.Time, result *ProcessResult) error {
	obs, _ := openExitObserver(tree.root)
	if obs != nil {
		defer obs.Close()
	}
	unreaped, timedOut, aborted := waitForProcessTrigger(ctx, tree.root, obs, timeout)
	result.TimedOut, result.Aborted = timedOut, aborted

	var waitErr error
	var waitDone <-chan error
	reaped := false
	if !unreaped {
		waitDone = reapProcess(cmd)
		select {
		case waitErr = <-waitDone:
			reaped = true
		case <-timeout:
			result.TimedOut = true
		case <-ctx.Done():
			result.Aborted = true
		}
	}

	if !reaped {
		grace := orphanGraceWindow
		if result.TimedOut || result.Aborted {
			grace = killGraceWindow
		}

		// Keep the root PID pinned while collecting and signaling its tree.
		_, result.KillEscalated = tree.terminate(unreaped, grace)
		if unreaped {
			waitDone = reapProcess(cmd)
		}
		timer := time.NewTimer(killJoinDeadline)
		select {
		case waitErr = <-waitDone:
		case <-timer.C:
			waitErr = fmt.Errorf("process %d could not be reaped after termination", tree.root)
		}
		timer.Stop()
	}

	alive, escalated := tree.sweepOrphans()
	result.TreeAlive = alive
	result.KillEscalated = result.KillEscalated || escalated
	return waitErr
}

// A successful observation leaves reaping to the caller. Poll process state if
// kqueue/pidfd is unavailable, and fall back to cmd.Wait on unsupported systems.
func waitForProcessTrigger(ctx context.Context, pid int, obs *exitObserver, timeout <-chan time.Time) (unreaped, timedOut, aborted bool) {
	if obs != nil {
		done := make(chan error, 1)
		go func() { done <- obs.Wait() }()
		select {
		case err := <-done:
			if err == nil {
				return true, false, false
			}
		case <-timeout:
			return true, true, false
		case <-ctx.Done():
			return true, false, true
		}
	}
	if !processTreeSupported {
		return false, false, false
	}

	ticker := time.NewTicker(groupPollMaxBackoff)
	defer ticker.Stop()
	for {
		root, err := readProcessEntry(pid)
		if err != nil {
			return false, false, false
		}
		if !root.alive {
			return true, false, false
		}
		select {
		case <-ticker.C:
		case <-timeout:
			return true, true, false
		case <-ctx.Done():
			return true, false, true
		}
	}
}

func reapProcess(cmd *exec.Cmd) <-chan error {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return done
}
