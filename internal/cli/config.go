package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func newConfigCmd(app *App) *cobra.Command {
	cfgCmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect or update global jtao configuration (~/.jtao/config.json)",
	}

	var maxGlobal, maxPerWorkspace, maxVerifies, minFreePct int
	var memoryGuard bool
	concCmd := &cobra.Command{
		Use:   "concurrency",
		Short: "Inspect or update run and verification concurrency limits and the memory guard",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var update scheduler.ConcurrencyConfigUpdate
			if cmd.Flags().Changed("global") {
				update.MaxConcurrentRuns = &maxGlobal
			}
			if cmd.Flags().Changed("per-workspace") {
				update.MaxConcurrentPerWorkspace = &maxPerWorkspace
			}
			if cmd.Flags().Changed("verifies") {
				update.MaxConcurrentVerifies = &maxVerifies
			}
			if cmd.Flags().Changed("memory-guard") {
				update.MemoryGuardEnabled = &memoryGuard
			}
			if cmd.Flags().Changed("min-free-pct") {
				update.MinAvailableMemoryPct = &minFreePct
			}
			if update != (scheduler.ConcurrencyConfigUpdate{}) {
				if err := scheduler.UpdateConcurrencyConfig(update); err != nil {
					return err
				}
			}
			status := scheduler.InspectConcurrencyStatus(cmd.Context())
			return app.printResult(cmd, status, func() string {
				summary := fmt.Sprintf(
					"concurrency: global=%d perWorkspace=%d (active=%d queued=%d, config=%s)\n"+
						"verify slots: max=%d active=%d queued=%d\n"+
						"memory guard: enabled=%t minAvailable=%d%% triggered=%t",
					status.MaxConcurrentRuns,
					status.MaxConcurrentPerWorkspace,
					status.ActiveRuns,
					status.QueuedRuns,
					status.ConfigPath,
					status.MaxConcurrentVerifies,
					status.ActiveVerifies,
					status.QueuedVerifies,
					status.MemoryGuardEnabled,
					status.MinAvailableMemoryPct,
					status.MemoryGuardTriggered,
				)
				if !status.HostMemory.Supported {
					return summary + "\nhost memory: unavailable"
				}
				return fmt.Sprintf("%s\nhost memory: total=%d MiB available=%d%% pressure=%s",
					summary, status.HostMemory.TotalMB, status.HostMemory.AvailablePct, status.HostMemory.PressureLevel)
			})
		},
	}
	concCmd.Flags().IntVar(&maxGlobal, "global", 0, "Max concurrent runs globally (0 = unlimited, default 2 or 3 based on host memory)")
	concCmd.Flags().IntVar(&maxPerWorkspace, "per-workspace", 0, "Max concurrent runs per repository (0 = unlimited, default 1 or 2 based on host memory)")
	concCmd.Flags().IntVar(&maxVerifies, "verifies", scheduler.DefaultMaxConcurrentVerifies, "Max concurrent host verification commands globally (0 = unlimited)")
	concCmd.Flags().BoolVar(&memoryGuard, "memory-guard", true, "Pause admission of additional runs under high memory pressure")
	concCmd.Flags().IntVar(&minFreePct, "min-free-pct", scheduler.DefaultMinAvailableMemoryPct, "Minimum available host memory percentage (0 = disable the percentage check)")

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

	cfgCmd.AddCommand(concCmd, newExecutionConfigCmd(app), getCmd, setCmd)
	return cfgCmd
}

func newExecutionConfigCmd(app *App) *cobra.Command {
	var nodeMaxOldSpaceMB int
	var disableMCP, childEnv []string
	execution := &cobra.Command{
		Use:   "execution",
		Short: "Inspect or update runner subprocess defaults",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var update scheduler.ExecutionConfigUpdate
			if cmd.Flags().Changed("node-max-old-space-mb") {
				update.NodeMaxOldSpaceMB = &nodeMaxOldSpaceMB
			}
			if cmd.Flags().Changed("disable-mcp") {
				update.CodexDisableMcpServers = &disableMCP
			}
			if cmd.Flags().Changed("child-env") {
				defaults := make(map[string]string, len(childEnv))
				if len(childEnv) != 1 || childEnv[0] != "" {
					for _, entry := range childEnv {
						key, value, ok := strings.Cut(entry, "=")
						if !ok || key == "" {
							return fmt.Errorf("--child-env requires KEY=VALUE or an empty flag to clear all defaults")
						}
						defaults[key] = value
					}
				}
				update.ChildEnv = &defaults
			}

			var cfg scheduler.ExecutionConfig
			var err error
			if update == (scheduler.ExecutionConfigUpdate{}) {
				cfg, err = scheduler.LoadExecutionConfig()
			} else {
				cfg, err = scheduler.UpdateExecutionConfig(update)
			}
			if err != nil {
				return err
			}
			return app.printResult(cmd, cfg, func() string {
				return fmt.Sprintf("nodeMaxOldSpaceMB=%d\ncodexDisableMcpServers=%q\nchildEnv=%q",
					cfg.NodeMaxOldSpaceMB, cfg.CodexDisableMcpServers, cfg.ChildEnv)
			})
		},
	}
	execution.Flags().IntVar(&nodeMaxOldSpaceMB, "node-max-old-space-mb", 0, "Default Node.js old-space limit in MB (0 clears the limit)")
	execution.Flags().StringSliceVar(&disableMCP, "disable-mcp", nil, "Replace configured Codex MCP servers to disable (repeatable or comma-separated, empty clears)")
	execution.Flags().StringArrayVar(&childEnv, "child-env", nil, "Replace child environment defaults (repeatable KEY=VALUE, empty clears)")
	return execution
}
