package scheduler

import (
	"context"
	"fmt"
	"os"
	"os/exec"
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
	command         string
}

// RunFinishAction reloads policy on explicit invocation. HTTP installs run
// through the server's job manager, while CLI callers wait for completion.
func RunFinishAction(ctx context.Context, wf *workflow.SQLiteService, jobs *deploy.JobManager, root, id, workItemID string) (any, error) {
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
			cmd := exec.CommandContext(ctx, "sh", "-c", a.command)
			cmd.Dir = workspace
			if workItemID != "" {
				cmd.Env = append(os.Environ(), "JTAO_WORK_ITEM_ID="+workItemID)
			}
			cmd.WaitDelay = 2 * time.Second
			out, err := cmd.CombinedOutput()
			if err != nil {
				return nil, fmt.Errorf("finish action %q: %w: %s", id, err, out)
			}
			return map[string]string{"actionId": id, "output": string(out)}, nil
		}
	}
	return nil, fmt.Errorf("unknown finish action %q", id)
}
