package cli

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao/internal/deploy"
)

func newDeployCmd(app *App) *cobra.Command {
	group := &cobra.Command{
		Use:   "deploy",
		Short: "Inspect and update configured local installations",
	}
	group.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Compare installed versions with their workspace HEADs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			targets, err := deploy.EvaluateAll(cmd.Context(), nil)
			if err != nil {
				return err
			}
			return app.printResult(cmd, targets, func() string {
				if len(targets) == 0 {
					return "(no deploy targets)"
				}
				var b strings.Builder
				for _, t := range targets {
					installed := t.InstalledShortHash
					if installed == "" && !t.InstalledAt.IsZero() {
						installed = t.InstalledAt.Format(time.RFC3339)
					}
					fmt.Fprintf(&b, "%s [%s] head=%s installed=%s pending=%d", t.ID, t.SyncState,
						cmp.Or(t.HeadShortHash, "-"), cmp.Or(installed, "-"), t.PendingCount)
					if t.DirtyWorktree {
						b.WriteString(" dirty")
					}
					if t.Error != "" {
						fmt.Fprintf(&b, " (%s)", t.Error)
					}
					b.WriteByte('\n')
				}
				return strings.TrimSuffix(b.String(), "\n")
			})
		},
	})
	for _, action := range []string{"install", "restart"} {
		group.AddCommand(&cobra.Command{
			Use:   action + " <target-id>",
			Short: "Run the configured " + action + " action and wait for completion",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				job, err := deploy.NewJobManager().Run(cmd.Context(), args[0], action)
				if job.JobID == "" {
					return err
				}
				if printErr := app.printResult(cmd, job, func() string {
					summary := fmt.Sprintf("%s %s [%s]", job.Action, args[0], job.Status)
					if job.LogTail != "" {
						summary += "\n" + strings.TrimSuffix(job.LogTail, "\n")
					}
					return summary
				}); printErr != nil {
					return printErr
				}
				return err
			},
		})
	}
	return group
}
