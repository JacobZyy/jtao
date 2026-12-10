package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func newConfigCmd(app *App) *cobra.Command {
	cfgCmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect or update global jtao configuration (~/.jtao/config.json)",
	}

	var maxGlobal, maxPerWorkspace int
	concCmd := &cobra.Command{
		Use:   "concurrency",
		Short: "Inspect or update global and per-workspace execution concurrency limits",
		RunE: func(cmd *cobra.Command, _ []string) error {
			changedGlobal := cmd.Flags().Changed("global")
			changedWS := cmd.Flags().Changed("per-workspace")
			if changedGlobal || changedWS {
				cfg := scheduler.LoadConcurrencyConfig()
				if changedGlobal {
					cfg.MaxConcurrentRuns = maxGlobal
				}
				if changedWS {
					cfg.MaxConcurrentPerWorkspace = maxPerWorkspace
				}
				if _, err := scheduler.SaveConcurrencyConfig(cfg); err != nil {
					return err
				}
			}
			status := scheduler.InspectConcurrencyStatus(cmd.Context())
			return app.printResult(cmd, status, func() string {
				return fmt.Sprintf(
					"concurrency: global=%d perWorkspace=%d (active=%d queued=%d, config=%s)",
					status.MaxConcurrentRuns,
					status.MaxConcurrentPerWorkspace,
					status.ActiveRuns,
					status.QueuedRuns,
					status.ConfigPath,
				)
			})
		},
	}
	concCmd.Flags().IntVar(&maxGlobal, "global", scheduler.DefaultMaxConcurrentRuns, "Max concurrent executing runs globally (0 = unlimited)")
	concCmd.Flags().IntVar(&maxPerWorkspace, "per-workspace", scheduler.DefaultMaxConcurrentPerWorkspace, "Max concurrent executing runs per repository (0 = unlimited)")

	printPolicy := func(cmd *cobra.Command, policy scheduler.WorkspacePolicy) error {
		return app.printResult(cmd, policy, func() string {
			return fmt.Sprintf("isolationMode=%s\ndeliveryMode=%s", policy.IsolationMode, policy.DeliveryMode)
		})
	}
	getCmd := &cobra.Command{
		Use:   "get",
		Short: "Show the effective policy for this workspace",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			policy, err := scheduler.ReadWorkspacePolicy(app.Workspace)
			if err != nil {
				return err
			}
			return printPolicy(cmd, policy)
		},
	}
	var isolationMode, deliveryMode string
	setCmd := &cobra.Command{
		Use:   "set",
		Short: "Set one or both policy defaults for this workspace",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			policy, err := scheduler.WriteWorkspacePolicy(app.Workspace, scheduler.WorkspacePolicy{
				IsolationMode: workflow.IsolationMode(isolationMode),
				DeliveryMode:  workflow.DeliveryMode(deliveryMode),
			})
			if err != nil {
				return err
			}
			return printPolicy(cmd, policy)
		},
	}
	setCmd.Flags().StringVar(&isolationMode, "isolation-mode", "", "worktree, direct, or readonly")
	setCmd.Flags().StringVar(&deliveryMode, "delivery-mode", "", "merge_and_push, branch_release, local_only, or report_only")

	cfgCmd.AddCommand(concCmd, getCmd, setCmd)
	return cfgCmd
}
