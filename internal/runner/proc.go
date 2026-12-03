package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

// ExecProcessGroup runs command in its own POSIX process group (Setpgid: true).
// Where supported (Darwin kqueue / Linux pidfd), it observes root exit without
// prematurely reaping the root process so its PGID stays pinned while orphan
// descendants are cleaned up via SIGTERM -> SIGKILL.
func ExecProcessGroup(ctx context.Context, command string, args []string, cwd string, env []string, timeout time.Duration) ProcessResult {
	start := time.Now()
	effectiveTimeout := timeout
	if effectiveTimeout <= 0 {
		effectiveTimeout = DefaultTurnTimeout
	}

	cmd := exec.Command(command, args...)
	cmd.Dir = cwd
	if len(env) > 0 {
		cmd.Env = env
	} else {
		cmd.Env = os.Environ()
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return ProcessResult{
			ExitCode:    -1,
			StartFailed: true,
			ElapsedMs:   time.Since(start).Milliseconds(),
			Err:         fmt.Errorf("start %s: %w", command, err),
		}
	}

	pid := cmd.Process.Pid
	timer := time.NewTimer(effectiveTimeout)
	defer timer.Stop()

	var (
		waitErr       error
		waitCompleted bool
		timedOut      bool
		aborted       bool
		killEscalated bool
	)

	if obs, obsErr := openExitObserver(pid); obsErr == nil {
		waitErr, waitCompleted, timedOut, aborted, killEscalated = waitObservedProcessGroup(ctx, cmd, pid, obs, timer.C)
	} else {
		waitErr, waitCompleted, timedOut, aborted, killEscalated = waitFallbackProcessGroup(ctx, cmd, pid, timer.C)
	}

	treeAlive := isProcessGroupAlive(pid)
	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	var stdoutStr, stderrStr string
	if waitCompleted {
		stdoutStr = stdoutBuf.String()
		stderrStr = stderrBuf.String()
	}

	return ProcessResult{
		ExitCode:      exitCode,
		TimedOut:      timedOut,
		Aborted:       aborted,
		TreeAlive:     treeAlive,
		KillEscalated: killEscalated,
		ChildPID:      pid,
		Stdout:        stdoutStr,
		Stderr:        stderrStr,
		ElapsedMs:     time.Since(start).Milliseconds(),
		Err:           waitErr,
	}
}

func waitObservedProcessGroup(
	ctx context.Context,
	cmd *exec.Cmd,
	pgid int,
	obs *exitObserver,
	timeoutCh <-chan time.Time,
) (waitErr error, waitCompleted, timedOut, aborted, killEscalated bool) {
	rootDone := make(chan error, 1)
	go func() {
		rootDone <- obs.Wait()
	}()

	rootExited := false
	select {
	case <-rootDone:
		rootExited = true
	case <-timeoutCh:
		timedOut = true
	case <-ctx.Done():
		aborted = true
	}

	// Signal the process group while the root child is still unreaped (PGID pinned).
	// For a normally exited root, this gracefully terminates surviving orphans without
	// affecting the root's exit status.
	_ = signalProcessGroup(pgid, syscall.SIGTERM)

	if !rootExited {
		grace := time.NewTimer(killGraceWindow)
		select {
		case <-rootDone:
			grace.Stop()
			rootExited = true
		case <-grace.C:
			killEscalated = true
			_ = signalProcessGroup(pgid, syscall.SIGKILL)
			killWait := time.NewTimer(killJoinDeadline)
			select {
			case <-rootDone:
				killWait.Stop()
				rootExited = true
			case <-killWait.C:
				_ = obs.Close()
				<-rootDone
				return fmt.Errorf("process group %d did not exit after SIGKILL", pgid), false, timedOut, aborted, true
			}
		}
	}

	_ = obs.Close()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	// Reap the root process and drain stdio pipes. If a stubborn orphan ignored SIGTERM
	// and keeps stdout/stderr pipes open, escalate to SIGKILL after orphanGraceWindow.
	reapGrace := time.NewTimer(orphanGraceWindow)
	select {
	case waitErr = <-waitDone:
		reapGrace.Stop()
		waitCompleted = true
	case <-reapGrace.C:
		killEscalated = true
		_ = signalProcessGroup(pgid, syscall.SIGKILL)
		killWait := time.NewTimer(killJoinDeadline)
		select {
		case waitErr = <-waitDone:
			killWait.Stop()
			waitCompleted = true
		case <-killWait.C:
			return fmt.Errorf("process group %d did not exit after SIGKILL", pgid), false, timedOut, aborted, true
		}
	}

	// Ensure any orphan descendants that detached stdio are also gone.
	if isProcessGroupAlive(pgid) {
		waitGroupExit(pgid, orphanGraceWindow)
		if isProcessGroupAlive(pgid) {
			killEscalated = true
			_ = signalProcessGroup(pgid, syscall.SIGKILL)
			waitGroupExit(pgid, killJoinDeadline)
		}
	}

	return waitErr, waitCompleted, timedOut, aborted, killEscalated
}

func waitFallbackProcessGroup(
	ctx context.Context,
	cmd *exec.Cmd,
	pgid int,
	timeoutCh <-chan time.Time,
) (waitErr error, waitCompleted, timedOut, aborted, killEscalated bool) {
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	select {
	case waitErr = <-waitCh:
		waitCompleted = true
	case <-timeoutCh:
		timedOut = true
		killEscalated, waitCompleted, waitErr = terminateProcessGroup(pgid, waitCh)
	case <-ctx.Done():
		aborted = true
		killEscalated, waitCompleted, waitErr = terminateProcessGroup(pgid, waitCh)
	}

	if isProcessGroupAlive(pgid) {
		_ = signalProcessGroup(pgid, syscall.SIGTERM)
		waitGroupExit(pgid, orphanGraceWindow)
		if isProcessGroupAlive(pgid) {
			killEscalated = true
			_ = signalProcessGroup(pgid, syscall.SIGKILL)
			waitGroupExit(pgid, killJoinDeadline)
		}
	}
	return waitErr, waitCompleted, timedOut, aborted, killEscalated
}

func terminateProcessGroup(pgid int, waitCh <-chan error) (killEscalated, waitCompleted bool, err error) {
	_ = signalProcessGroup(pgid, syscall.SIGTERM)

	grace := time.NewTimer(killGraceWindow)
	defer grace.Stop()
	select {
	case err = <-waitCh:
		return false, true, err
	case <-grace.C:
	}

	_ = signalProcessGroup(pgid, syscall.SIGKILL)
	killWait := time.NewTimer(killJoinDeadline)
	defer killWait.Stop()
	select {
	case err = <-waitCh:
		return true, true, err
	case <-killWait.C:
		return true, false, fmt.Errorf("process group %d did not exit after SIGKILL", pgid)
	}
}

func signalProcessGroup(pgid int, sig syscall.Signal) error {
	if pgid <= 0 {
		return nil
	}
	err := syscall.Kill(-pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func waitGroupExit(pgid int, timeout time.Duration) {
	until := time.Now().Add(timeout)
	backoff := groupPollInitBackoff
	for isProcessGroupAlive(pgid) {
		remaining := time.Until(until)
		if remaining <= 0 {
			return
		}
		if backoff > remaining {
			backoff = remaining
		}
		time.Sleep(backoff)
		backoff *= 2
		if backoff > groupPollMaxBackoff {
			backoff = groupPollMaxBackoff
		}
	}
}

func isProcessGroupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
