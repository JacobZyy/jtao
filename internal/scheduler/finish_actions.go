package scheduler

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/JacobZyy/jtao/internal/deploy"
	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

type FinishAction struct {
	ID              string `json:"id"`
	Label           string `json:"label"`
	Kind            string `json:"kind"`
	TargetID        string `json:"targetId,omitempty"`
	Primary         bool   `json:"primary,omitempty"`
	Provider        string `json:"provider,omitempty"`
	PromptTemplate  string `json:"promptTemplate,omitempty"`
	LocalExecutable bool   `json:"localExecutable"`
	HasPreview      bool   `json:"hasPreview,omitempty"`
	command         string
	previewCommand  string
}

// RunFinishAction reloads policy on explicit invocation. HTTP installs run
// through the server's job manager, while CLI callers wait for completion.
func RunFinishAction(ctx context.Context, wf *workflow.SQLiteService, jobs *deploy.JobManager, root, id, workItemID, mode string) (any, error) {
	if mode == "" {
		mode = "run"
	}
	if mode != "run" && mode != "preview" {
		return nil, fmt.Errorf("invalid finish action mode %q", mode)
	}
	workspace, _, err := workspacePolicyLocation(root)
	if err != nil {
		return nil, err
	}
	actions, err := ReadFinishActions(workspace)
	if err != nil {
		return nil, err
	}
	for _, a := range actions {
		if a.ID != id {
			continue
		}
		if !a.LocalExecutable {
			return nil, fmt.Errorf("finish action %q is not locally executable", id)
		}
		if mode == "preview" && !a.HasPreview {
			return nil, fmt.Errorf("finish action %q has no preview command", id)
		}
		switch a.Kind {
		case "git_push":
			return runner.PushPrimaryWorktree(ctx, workspace)
		case "prune_worktrees":
			return SweepTerminalWorktrees(ctx, wf, workspace, false)
		case "deploy_target":
			if jobs != nil {
				return jobs.Install(a.TargetID)
			}
			return new(deploy.JobManager).Run(ctx, a.TargetID, "install")
		case "command":
			return a.runCommand(ctx, workspace, workItemID, mode)
		}
	}
	return nil, fmt.Errorf("unknown finish action %q", id)
}

type FinishCommandResult struct {
	ActionID string `json:"actionId"`
	Mode     string `json:"mode"`
	OK       bool   `json:"ok"`
	Output   string `json:"output"`
	Error    string `json:"error,omitempty"`
}

type finishOutput struct{ buf bytes.Buffer }

func (out *finishOutput) Write(p []byte) (int, error) {
	const limit = 64 << 10
	n := len(p)
	if n > limit {
		p = p[n-limit:]
	}
	if excess := out.buf.Len() + len(p) - limit; excess > 0 {
		out.buf.Next(excess)
	}
	out.buf.Write(p)
	return n, nil
}

func (a FinishAction) runCommand(ctx context.Context, workspace, workItemID, mode string) (FinishCommandResult, error) {
	command := a.command
	if mode == "preview" {
		command = a.previewCommand
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = workspace
	if workItemID != "" {
		cmd.Env = append(os.Environ(), "JTAO_WORK_ITEM_ID="+workItemID)
	}
	// Cancel the shell's children along with the shell.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	var out finishOutput
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	result := FinishCommandResult{ActionID: a.ID, Mode: mode, OK: err == nil, Output: out.buf.String()}
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		err = fmt.Errorf("finish action %q: %w", a.ID, err)
		result.Error = err.Error()
	}
	return result, err
}
