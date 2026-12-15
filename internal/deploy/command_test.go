package deploy

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestCommandEscalatesAfterGrace(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", "trap '' TERM; touch ready; exec sleep 10")
	cmd.Dir = t.TempDir()
	const grace = 150 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- runCommand(cmd, nil, nil, grace) }()
	for deadline := time.Now().Add(3 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(cmd.Dir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("command not ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err == nil || time.Since(start) < grace || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("expected SIGKILL after grace, got %v after %s", err, time.Since(start))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("command survived grace period")
	}
}
