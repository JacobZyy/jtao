package deploy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const probeTimeout = 5 * time.Second

func runCommand(cmd *exec.Cmd, stdout, stderr io.Writer, grace time.Duration) error {
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		group := -cmd.Process.Pid
		err := syscall.Kill(group, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		if err != nil {
			return err
		}
		// Wait reaps the leader concurrently. Its children may still be
		// cleaning up, so check the group until it disappears.
		deadline := time.Now().Add(grace)
		for time.Now().Before(deadline) {
			if errors.Is(syscall.Kill(group, 0), syscall.ESRCH) {
				return nil
			}
			time.Sleep(20 * time.Millisecond)
		}
		err = syscall.Kill(group, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd.Run()
}

type limitedOutput struct {
	buf   bytes.Buffer
	limit int
}

func (out *limitedOutput) Write(p []byte) (int, error) {
	if len(p) > out.limit-out.buf.Len() {
		return 0, errors.New("probe output too large")
	}
	return out.buf.Write(p)
}

func probe(ctx context.Context, dir string, limit int, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if name == "ps" {
		cmd.Env = append(cmd.Environ(), "LC_ALL=C", "TZ=UTC0")
	}
	out := limitedOutput{limit: limit}
	err := runCommand(cmd, &out, nil, time.Second)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return out.buf.String(), err
}
