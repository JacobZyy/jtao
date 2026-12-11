package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao/internal/scheduler"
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

	cfgCmd.AddCommand(concCmd)
	return cfgCmd
}
