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

// A shell command can leave children holding the output pipe. Kill its whole
// group on cancellation and bound the wait for inherited descriptors.
func runCommand(cmd *exec.Cmd, stdout, stderr io.Writer) error {
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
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
	err := runCommand(cmd, &out, nil)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return out.buf.String(), err
}
