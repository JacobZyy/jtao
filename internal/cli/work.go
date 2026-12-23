package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/verifyenv"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func newWorkCmd(app *App) *cobra.Command {
	workCmd := &cobra.Command{
		Use:   "work",
		Short: "Manage unified WorkItem task DAGs, tokens, and real verification receipts",
	}

	roots := func(all bool) ([]string, error) {
		paths := []string{app.Workspace}
		if all {
			registered, err := workflow.ListRegisteredWorkspaces()
			if err != nil {
				return nil, err
			}
			paths = append(paths, registered...)
		}
		return paths, nil
	}
	var healthAll bool
	health := &cobra.Command{Use: "disk-health", Short: "Show host free space and JTAO checkout sizes", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		paths, err := roots(healthAll)
		if err != nil {
			return err
		}
		report := runner.ScanWorktreeHealth(cmd.Context(), paths)
		if err := cmd.Context().Err(); err != nil {
			return err
		}
		return app.printResult(cmd, report, func() string {
			lines := []string{fmt.Sprintf("status=%s freeBytes=%d totalBytes=%d worktrees=%d worktreeBytes=%d", report.Status, report.FreeBytes, report.TotalBytes, report.WorktreeCount, report.WorktreeBytes)}
			for _, item := range report.Worktrees {
				lines = append(lines, fmt.Sprintf("%d %s", item.Bytes, item.Path))
			}
			return strings.Join(append(lines, report.Errors...), "\n")
		})
	}}
	health.Flags().BoolVar(&healthAll, "all-workspaces", false, "Include all registered workspaces")
	workCmd.AddCommand(health)
	var dryRun, pruneAll, stripStale bool
	prune := &cobra.Command{
		Use: "prune-worktrees", Short: "Clean leftover worktrees for terminal work items", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			paths, err := roots(pruneAll)
			if err != nil {
				return err
			}
			result, sweepErr := scheduler.SweepAllWorkspaces(cmd.Context(), app.Workflow, paths, dryRun, stripStale)
			if err := app.printResult(cmd, result, func() string {
				return formatWorktreeSweep(result)
			}); err != nil {
				return err
			}
			return sweepErr
		},
	}
	prune.Flags().BoolVar(&pruneAll, "all-workspaces", false, "Include all registered workspaces")
	prune.Flags().BoolVar(&stripStale, "strip-stale", false, "Strip ignored build caches of idle resumable runs after 24 hours")
	prune.Flags().BoolVar(&dryRun, "dry-run", false, "List candidate paths without removing worktrees or pruning Git registrations")
	workCmd.AddCommand(prune)
	var finishItemID string
	var preview bool
	finish := &cobra.Command{Use: "finish [action-id]", Short: "List finish actions or run one by ID", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		var result any
		var err error
		if len(args) == 0 {
			result, err = scheduler.ReadFinishActions(app.Workspace)
		} else {
			mode := "run"
			if preview {
				mode = "preview"
			}
			result, err = scheduler.RunFinishAction(cmd.Context(), app.Workflow, nil, app.Workspace, args[0], finishItemID, mode)
		}
		if err != nil {
			if _, ok := result.(scheduler.FinishCommandResult); !ok {
				return err
			}
		}
		if printErr := app.printResult(cmd, result, func() string { data, _ := json.MarshalIndent(result, "", "  "); return string(data) }); printErr != nil {
			return printErr
		}
		return err
	}}
	finish.Flags().BoolVar(&preview, "preview", false, "Run the configured preview command")
	finish.Flags().StringVar(&finishItemID, "work-item", "", "Work item ID for the finish action")
	finish.Flags().StringVar(&finishItemID, "work-item-id", "", "Work item ID for the finish action")
	workCmd.AddCommand(finish)

	// jtao work create
	var id, title, objective, blueprint, graphFile, originClient, originSessionID string
	var isolationMode, deliveryMode string
	var dependsOnFlags []string
	var setActive, exportMD, dualAxis bool
	createCmd := &cobra.Command{
		Use:   "create",
		Short: "Create a WorkItem from a blueprint or custom DAG JSON",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var nodes []workflow.TaskNode
			var edges []workflow.TaskEdge
			var dependsOn []workflow.WorkItemDependency
			if strings.TrimSpace(graphFile) != "" {
				raw, err := os.ReadFile(graphFile)
				if err != nil {
					return err
				}
				var parsed struct {
					Nodes     []workflow.TaskNode           `json:"nodes"`
					Edges     []workflow.TaskEdge           `json:"edges"`
					DependsOn []workflow.WorkItemDependency `json:"dependsOn"`
				}
				if err := json.Unmarshal(raw, &parsed); err != nil {
					return fmt.Errorf("parse graph file: %w", err)
				}
				nodes = parsed.Nodes
				edges = parsed.Edges
				dependsOn = append(dependsOn, parsed.DependsOn...)
			}
			for _, rawDep := range dependsOnFlags {
				trimmed := strings.TrimSpace(rawDep)
				if trimmed == "" {
					continue
				}
				dependsOn = append(dependsOn, workflow.WorkItemDependency{WorkItemID: trimmed})
			}
			policy, err := scheduler.ResolveWorkspacePolicy(app.Workspace, scheduler.WorkspacePolicy{
				IsolationMode: workflow.IsolationMode(isolationMode),
				DeliveryMode:  workflow.DeliveryMode(deliveryMode),
			})
			if err != nil {
				return err
			}
			input := workflow.CreateWorkItemInput{
				WorkspaceRoot:   app.Workspace,
				ID:              id,
				Title:           title,
				Objective:       objective,
				Blueprint:       blueprint,
				DualAxisReview:  dualAxis,
				IsolationMode:   policy.IsolationMode,
				DeliveryMode:    policy.DeliveryMode,
				OriginClient:    originClient,
				OriginSessionID: originSessionID,
				DependsOn:       dependsOn,
				Nodes:           nodes,
				Edges:           edges,
				SetActive:       setActive,
				ExportMarkdown:  exportMD,
			}
			if threadID := strings.TrimSpace(os.Getenv("T3CODE_THREAD_ID")); threadID != "" {
				input.OriginClient, input.OriginSessionID = "t3code", threadID
			}
			detail, err := app.Workflow.CreateWorkItem(cmd.Context(), input)
			if err != nil {
				return err
			}
			return app.printResult(cmd, detail, func() string {
				return fmt.Sprintf("work item created: %s (%d nodes, blueprint=%s)", detail.ID, len(detail.Nodes), detail.Blueprint)
			})
		},
	}
	createCmd.Flags().StringVar(&id, "id", "", "Canonical WorkItem ID")
	createCmd.Flags().StringVar(&title, "title", "", "WorkItem title")
	createCmd.Flags().StringVar(&objective, "objective", "", "WorkItem objective")
	createCmd.Flags().BoolVar(&dualAxis, "dual-axis-review", false, "Enable standards and specification review for feature, bugfix or refactor")
	createCmd.Flags().StringVar(&blueprint, "blueprint", "single", "single|feature|bugfix|refactor|security")
	createCmd.Flags().StringVar(&isolationMode, "isolation-mode", "", "worktree|direct|readonly (defaults to workspace policy)")
	createCmd.Flags().StringVar(&deliveryMode, "delivery-mode", "", "merge_and_push|local_only|report_only (defaults to workspace policy)")
	createCmd.Flags().StringVar(&graphFile, "graph", "", "Path to JSON file with {nodes, edges, dependsOn}. Prefer verifySpec command + args array + env object")
	createCmd.Flags().StringVar(&originClient, "origin-client", "", "Fallback origin client when T3CODE_THREAD_ID is unset")
	createCmd.Flags().StringVar(&originSessionID, "origin-session-id", "", "Fallback origin session ID when T3CODE_THREAD_ID is unset")
	createCmd.Flags().StringSliceVar(&dependsOnFlags, "depends-on", nil, "Upstream WorkItem IDs in this workspace")
	createCmd.Flags().BoolVar(&setActive, "active", true, "Set as workspace active WorkItem")
	createCmd.Flags().BoolVar(&exportMD, "export-md", true, "Project .jtao/workflow/plans/<date>-<id>.md")

	// jtao work status
	var statusID string
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Inspect a WorkItem's DAG nodes and DoneGate",
		RunE: func(cmd *cobra.Command, _ []string) error {
			var detail *workflow.WorkItemDetail
			var err error
			if statusID != "" {
				detail, err = app.Workflow.GetWorkItem(cmd.Context(), app.Workspace, statusID)
			} else {
				detail, err = app.Workflow.GetActiveWorkItem(cmd.Context(), app.Workspace)
			}
			if err != nil {
				return err
			}
			if detail == nil {
				return fmt.Errorf("no matching work item found")
			}
			gate, _ := app.Workflow.EvaluateDoneGate(cmd.Context(), app.Workspace, detail.ID)
			out := map[string]any{"workItem": detail, "doneGate": gate}
			return app.printResult(cmd, out, func() string {
				var b strings.Builder
				fmt.Fprintf(&b, "WorkItem %s [%s] (%s)\n", detail.ID, detail.Status, detail.Title)
				for _, n := range detail.Nodes {
					fmt.Fprintf(&b, "  - %-16s [%-8s] role=%s %s\n", n.ID, n.Status, n.Role, n.Title)
				}
				fmt.Fprintf(&b, "DoneGate: ok=%v (%d/%d done, %d evidence)\n", gate.OK, gate.NodesDone, gate.NodesTotal, gate.EvidenceRefs)
				return strings.TrimRight(b.String(), "\n")
			})
		},
	}
	statusCmd.Flags().StringVar(&statusID, "id", "", "WorkItem ID (defaults to active)")

	// jtao work list
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List WorkItems in workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			items, err := app.Workflow.ListWorkItems(cmd.Context(), app.Workspace, nil, 30)
			if err != nil {
				return err
			}
			return app.printResult(cmd, items, func() string {
				if len(items) == 0 {
					return "(no work items)"
				}
				var b strings.Builder
				for _, wi := range items {
					star := " "
					if wi.IsActive {
						star = "*"
					}
					fmt.Fprintf(&b, "%s %-24s [%-9s] %s\n", star, wi.ID, wi.Status, wi.Title)
				}
				return strings.TrimRight(b.String(), "\n")
			})
		},
	}

	// jtao work claim
	var claimID, claimNode string
	var reopenBlocked bool
	claimCmd := &cobra.Command{
		Use:   "claim",
		Short: "Claim the next ready node and issue a one-time execution token",
		RunE: func(cmd *cobra.Command, _ []string) error {
			wiID := claimID
			if wiID == "" {
				active, err := app.Workflow.GetActiveWorkItem(cmd.Context(), app.Workspace)
				if err != nil || active == nil {
					return fmt.Errorf("no active work item found")
				}
				wiID = active.ID
			}
			claimed, err := app.Workflow.ClaimNodeWithInput(cmd.Context(), workflow.ClaimNodeInput{
				WorkspaceRoot: app.Workspace, WorkItemID: wiID, NodeID: claimNode, ReopenBlocked: reopenBlocked,
			})
			if err != nil {
				return err
			}
			if claimed == nil {
				return fmt.Errorf("no ready nodes in work item %s", wiID)
			}
			return app.printResult(cmd, claimed, func() string {
				return fmt.Sprintf("claimed %s/%s token=%s", claimed.WorkItemID, claimed.Node.ID, claimed.ExecutionToken)
			})
		},
	}
	claimCmd.Flags().BoolVar(&reopenBlocked, "reopen-blocked", false, "Allow claiming a blocked node with satisfied dependencies. Normal submission checks still apply.")
	claimCmd.Flags().StringVar(&claimID, "id", "", "WorkItem ID (defaults to active)")
	claimCmd.Flags().StringVar(&claimNode, "node", "", "Specific ready node ID")

	// jtao work submit
	var subWork, subNode, subToken, subStatus, subSummary, subReceipt string
	var subRefs []string
	submitCmd := &cobra.Command{
		Use:   "submit",
		Short: "Submit node outcome and real receipt/evidence to advance the DAG",
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := app.Workflow.SubmitNodeResult(cmd.Context(), workflow.SubmitNodeResultInput{
				WorkspaceRoot:  app.Workspace,
				WorkItemID:     subWork,
				NodeID:         subNode,
				ExecutionToken: subToken,
				Status:         subStatus,
				Summary:        subSummary,
				ReceiptID:      subReceipt,
				EvidenceRefs:   subRefs,
				Handoff: &workflow.NodeHandoff{
					Status:       subStatus,
					Summary:      subSummary,
					EvidenceRefs: subRefs,
				},
			})
			if err != nil {
				return err
			}
			return app.printResult(cmd, res, func() string {
				return fmt.Sprintf("decision=%s node=%s(%s) next=%v reason=%s", res.Decision, res.Node.ID, res.Node.Status, res.NextNodeIDs, res.Reason)
			})
		},
	}
	submitCmd.Flags().StringVar(&subWork, "id", "", "WorkItem ID")
	submitCmd.Flags().StringVar(&subNode, "node", "", "Node ID")
	submitCmd.Flags().StringVar(&subToken, "token", "", "One-time execution token")
	submitCmd.Flags().StringVar(&subStatus, "status", "pass", "pass|blocked|needs-input|fail")
	submitCmd.Flags().StringVar(&subSummary, "summary", "", "Summary")
	submitCmd.Flags().StringVar(&subReceipt, "receipt", "", "Real receipt:<id>")
	submitCmd.Flags().StringSliceVar(&subRefs, "ref", nil, "Additional evidence refs")
	_ = submitCmd.MarkFlagRequired("id")
	_ = submitCmd.MarkFlagRequired("node")
	_ = submitCmd.MarkFlagRequired("token")

	// jtao work receipt run -- <cmd...>
	receiptCmd := &cobra.Command{Use: "receipt", Short: "Execute and verify real command receipts"}
	var recWork, recNode string
	var recEnv []string
	receiptRunCmd := &cobra.Command{
		Use:   "run -- <command> [args...]",
		Short: "Run a local verification command and persist receipt:<id>",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			overrides := make(map[string]string, len(recEnv))
			for _, entry := range recEnv {
				key, value, ok := strings.Cut(entry, "=")
				if !ok || key == "" {
					return fmt.Errorf("--env requires KEY=VALUE")
				}
				overrides[key] = value
			}
			env, err := verifyenv.Entries(overrides)
			if err != nil {
				return err
			}
			exec := runner.ReceiptExecutor{
				Sink: func(rctx context.Context, root string, rec runner.ReceiptRecord) (string, error) {
					stored, err := app.Workflow.RecordReceipt(rctx, root, workflow.ExecutionReceipt{
						TreeHash:      rec.TreeHash,
						WorkItemID:    rec.WorkItemID,
						NodeID:        rec.NodeID,
						RunID:         rec.RunID,
						Command:       rec.Command,
						Args:          rec.Args,
						EnvSHA256:     rec.EnvSHA256,
						Cwd:           rec.Cwd,
						ExitCode:      rec.ExitCode,
						TimedOut:      rec.TimedOut,
						DurationMs:    rec.DurationMs,
						StdoutSHA256:  rec.StdoutSHA256,
						StderrSHA256:  rec.StderrSHA256,
						OutputExcerpt: rec.OutputExcerpt,
						FailureKind:   rec.FailureKind,
						ArtifactRef:   rec.ArtifactRef,
						ExecError:     rec.ExecError,
					})
					if err != nil {
						return "", err
					}
					return stored.ID, nil
				},
			}
			out, err := exec.RunAndRecord(cmd.Context(), runner.ReceiptExecInput{
				WorkspaceRoot: app.Workspace,
				ExecutionCwd:  app.Workspace,
				WorkItemID:    recWork,
				NodeID:        recNode,
				Command:       args[0],
				Args:          args[1:],
				Env:           env,
			})
			if err != nil {
				return err
			}
			return app.printResult(cmd, out, func() string {
				if out.Record.ExecError != "" {
					return fmt.Sprintf("receipt=%s exit=%d duration=%dms error=%s", out.ReceiptID, out.Record.ExitCode, out.Record.DurationMs, out.Record.ExecError)
				}
				return fmt.Sprintf("receipt=%s exit=%d duration=%dms", out.ReceiptID, out.Record.ExitCode, out.Record.DurationMs)
			})
		},
	}
	receiptRunCmd.Flags().StringVar(&recWork, "id", "", "WorkItem ID")
	receiptRunCmd.Flags().StringVar(&recNode, "node", "", "Node ID")
	receiptRunCmd.Flags().StringArrayVar(&recEnv, "env", nil, "Verification environment override (repeatable KEY=VALUE, must match verifySpec.env)")
	receiptCmd.AddCommand(receiptRunCmd)

	// jtao work export-md
	var mdID string
	exportMDCmd := &cobra.Command{
		Use:   "export-md",
		Short: "Project a WorkItem into .jtao/workflow/plans/<date>-<id>.md",
		RunE: func(cmd *cobra.Command, _ []string) error {
			wiID := mdID
			if wiID == "" {
				active, err := app.Workflow.GetActiveWorkItem(cmd.Context(), app.Workspace)
				if err != nil || active == nil {
					return fmt.Errorf("no active work item found")
				}
				wiID = active.ID
			}
			relPath, _, err := app.Workflow.ExportMarkdown(cmd.Context(), app.Workspace, wiID)
			if err != nil {
				return err
			}
			return app.printResult(cmd, map[string]string{"path": relPath}, func() string { return "exported: " + relPath })
		},
	}
	exportMDCmd.Flags().StringVar(&mdID, "id", "", "WorkItem ID (defaults to active)")

	// jtao work cancel
	var cancelID, cancelReason string
	cancelCmd := &cobra.Command{
		Use:   "cancel",
		Short: "Stop any running worker and mark a WorkItem as terminally cancelled",
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := scheduler.CancelWorkItem(cmd.Context(), app.Workflow, app.Workspace, cancelID, "", cancelReason)
			if err != nil {
				return err
			}
			return app.printResult(cmd, res, func() string {
				return fmt.Sprintf("work item cancelled: %s [%s]", res.WorkItem.ID, res.WorkItem.Status)
			})
		},
	}
	cancelCmd.Flags().StringVar(&cancelID, "id", "", "WorkItem ID (defaults to active)")
	cancelCmd.Flags().StringVar(&cancelReason, "reason", "operator-cancelled", "Cancellation reason")

	workCmd.AddCommand(createCmd, statusCmd, listCmd, claimCmd, submitCmd, receiptCmd, exportMDCmd, cancelCmd)
	return workCmd
}

func newSoloCmd(app *App) *cobra.Command {
	soloCmd := &cobra.Command{
		Use:   "solo",
		Short: "Run, resume, inspect, or stop graph-driven Solo agent loops",
	}

	var wiID, runIDFlag, provider, baseRef, isolationMode, deliveryMode string
	var ignoreDeps, ignoreConcurrency, dryRun, unattended, safeBypass bool
	var maxIter, timeoutSec, quotaMax, quotaWinMin, cadenceBaseSec, cadenceMaxSec, quietThreshold int
	runCmd := &cobra.Command{
		Use:   "run",
		Short: "Run a graph-driven Solo loop against a WorkItem",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if wiID == "" {
				active, err := app.Workflow.GetActiveWorkItem(cmd.Context(), app.Workspace)
				if err != nil || active == nil {
					return fmt.Errorf("provide --work-item or create an active work item first")
				}
				wiID = active.ID
			}
			svc := app.newSoloService()
			in := scheduler.SoloRunInput{
				WorkspaceRoot:      app.Workspace,
				WorkItemID:         wiID,
				RunID:              runIDFlag,
				Provider:           provider,
				IsolationMode:      workflow.IsolationMode(isolationMode),
				DeliveryMode:       workflow.DeliveryMode(deliveryMode),
				IgnoreDependencies: ignoreDeps,
				IgnoreConcurrency:  ignoreConcurrency,
				BaseRef:            baseRef,
				MaxIterations:      maxIter,
				TurnTimeout:        time.Duration(timeoutSec) * time.Second,
			}
			if dryRun {
				rep, err := svc.DryRun(cmd.Context(), in)
				if err != nil {
					return err
				}
				return app.printResult(cmd, rep, func() string {
					return fmt.Sprintf("dry-run verdict=%s workItem=%s provider=%s ready=%v", rep.Verdict, rep.WorkItemID, rep.Provider, rep.ReadyNodes)
				})
			}
			in.Pacing = scheduler.PacingConfig{
				Enabled:        unattended || quotaMax > 0 || cadenceBaseSec > 0 || quietThreshold > 0,
				QuotaMaxTurns:  quotaMax,
				QuotaWindow:    time.Duration(quotaWinMin) * time.Minute,
				CadenceBase:    time.Duration(cadenceBaseSec) * time.Second,
				CadenceMax:     time.Duration(cadenceMaxSec) * time.Second,
				QuietThreshold: quietThreshold,
				SafeBypass:     safeBypass,
			}
			res, err := svc.Run(cmd.Context(), in)
			if err != nil {
				return err
			}
			return app.printResult(cmd, res, func() string {
				return fmt.Sprintf("solo run %s finished: status=%s turns=%d note=%s", res.Run.ID, res.Run.Status, res.Turns, res.FinalNote)
			})
		},
	}
	runCmd.Flags().StringVar(&wiID, "work-item", "", "WorkItem ID (defaults to active)")
	runCmd.Flags().StringVar(&runIDFlag, "run-id", "", "Optional pre-allocated Run ID")
	runCmd.Flags().StringVar(&provider, "provider", "codex", "codex|claude")
	runCmd.Flags().StringVar(&isolationMode, "isolation-mode", "", "worktree|direct|readonly (defaults to WorkItem policy)")
	runCmd.Flags().StringVar(&deliveryMode, "delivery-mode", "", "merge_and_push|local_only|report_only (defaults to WorkItem policy)")
	runCmd.Flags().BoolVar(&ignoreDeps, "ignore-dependencies", false, "Bypass upstream WorkItem dependency wait and start immediately")
	runCmd.Flags().BoolVar(&ignoreConcurrency, "ignore-concurrency", false, "Bypass run and host verification concurrency limits")
	runCmd.Flags().StringVar(&baseRef, "base-ref", "HEAD", "Base git ref for worktree isolation")
	runCmd.Flags().IntVar(&maxIter, "max-iterations", 20, "Maximum loop iterations")
	runCmd.Flags().IntVar(&timeoutSec, "timeout-sec", 1800, "Per-turn timeout in seconds")
	runCmd.Flags().BoolVar(&unattended, "unattended", false, "Enable unattended pacing gate (quota/cadence/quiet/safe-bypass)")
	runCmd.Flags().IntVar(&quotaMax, "quota", 0, "Max material turns per rolling quota window (0 = unlimited)")
	runCmd.Flags().IntVar(&quotaWinMin, "quota-window-min", 60, "Rolling quota window in minutes")
	runCmd.Flags().IntVar(&cadenceBaseSec, "cadence-base-sec", 0, "Base backoff seconds for monitor_wait cadence")
	runCmd.Flags().IntVar(&cadenceMaxSec, "cadence-max-sec", 300, "Max backoff seconds for monitor_wait cadence")
	runCmd.Flags().IntVar(&quietThreshold, "quiet-threshold", 0, "Consecutive noop turns before quiet stop")
	runCmd.Flags().BoolVar(&safeBypass, "safe-bypass", true, "Grant one read-only probe turn before human-gate stop when --unattended")
	runCmd.Flags().BoolVar(&dryRun, "dry-run", false, "Check readiness without calling any model")

	var resumeRunID, resumeProvider string
	var resumeMax int
	var resumeUnattended, resumeIgnoreDeps, resumeIgnoreConc bool
	resumeCmd := &cobra.Command{
		Use:   "resume",
		Short: "Resume a stopped or crashed Solo run",
		RunE: func(cmd *cobra.Command, _ []string) error {
			pacing := scheduler.PacingConfig{Enabled: resumeUnattended, SafeBypass: resumeUnattended}
			res, err := app.newSoloService().ResumeWithOptions(cmd.Context(), scheduler.SoloResumeInput{
				WorkspaceRoot:      app.Workspace,
				RunID:              resumeRunID,
				Provider:           resumeProvider,
				MaxIterations:      resumeMax,
				Pacing:             pacing,
				IgnoreDependencies: resumeIgnoreDeps,
				IgnoreConcurrency:  resumeIgnoreConc,
			})
			if err != nil {
				return err
			}
			return app.printResult(cmd, res, func() string {
				return fmt.Sprintf("solo resume %s finished: status=%s turns=%d note=%s", res.Run.ID, res.Run.Status, res.Turns, res.FinalNote)
			})
		},
	}
	resumeCmd.Flags().StringVar(&resumeRunID, "run", "", "Run ID to resume")
	resumeCmd.Flags().StringVar(&resumeProvider, "provider", "", "Optional provider override (codex|claude)")
	resumeCmd.Flags().IntVar(&resumeMax, "max-iterations", 0, "Optional updated max iterations")
	resumeCmd.Flags().BoolVar(&resumeUnattended, "unattended", false, "Resume with unattended pacing gate enabled")
	resumeCmd.Flags().BoolVar(&resumeIgnoreDeps, "ignore-dependencies", false, "Bypass upstream WorkItem dependency wait and start immediately")
	resumeCmd.Flags().BoolVar(&resumeIgnoreConc, "ignore-concurrency", false, "Bypass run and host verification concurrency limits")
	_ = resumeCmd.MarkFlagRequired("run")

	var stopRunID, stopReason string
	stopCmd := &cobra.Command{
		Use:   "stop",
		Short: "Request graceful stop for an active Solo run",
		RunE: func(cmd *cobra.Command, _ []string) error {
			rec, err := app.newSoloService().Stop(cmd.Context(), app.Workspace, stopRunID, stopReason)
			if err != nil {
				return err
			}
			return app.printResult(cmd, rec, func() string {
				return fmt.Sprintf("stop requested on %s (reason=%s)", rec.ID, rec.StopReason)
			})
		},
	}
	stopCmd.Flags().StringVar(&stopRunID, "run", "", "Run ID")
	stopCmd.Flags().StringVar(&stopReason, "reason", "operator-request", "Stop reason")
	_ = stopCmd.MarkFlagRequired("run")

	var stRunID, stWorkID string
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show status of a Solo run",
		RunE: func(cmd *cobra.Command, _ []string) error {
			rec, err := app.newSoloService().Status(cmd.Context(), app.Workspace, stRunID, stWorkID)
			if err != nil {
				return err
			}
			if rec == nil {
				return fmt.Errorf("no matching run found")
			}
			return app.printResult(cmd, rec, func() string {
				return fmt.Sprintf("run=%s workItem=%s status=%s iter=%d/%d summary=%s", rec.ID, rec.WorkItemID, rec.Status, rec.CurrentIteration, rec.MaxIterations, rec.SummaryText)
			})
		},
	}
	statusCmd.Flags().StringVar(&stRunID, "run", "", "Run ID")
	statusCmd.Flags().StringVar(&stWorkID, "work-item", "", "WorkItem ID")

	soloCmd.AddCommand(runCmd, resumeCmd, stopCmd, statusCmd)
	return soloCmd
}

func newTeamCmd(app *App) *cobra.Command {
	teamCmd := &cobra.Command{
		Use:   "team",
		Short: "Plan, run, or retry-blocked multi-role concurrent WorkItem DAGs",
	}

	var planWI string
	var planConc int
	planCmd := &cobra.Command{
		Use:   "plan",
		Short: "Preview execution waves and validate file ownership rules without calling any model",
		RunE: func(cmd *cobra.Command, _ []string) error {
			wiID := planWI
			if wiID == "" {
				active, err := app.Workflow.GetActiveWorkItem(cmd.Context(), app.Workspace)
				if err != nil || active == nil {
					return fmt.Errorf("provide --work-item or create an active work item first")
				}
				wiID = active.ID
			}
			preview, err := app.newTeamService().Plan(cmd.Context(), scheduler.TeamRunInput{
				WorkspaceRoot: app.Workspace,
				WorkItemID:    wiID,
				Concurrency:   planConc,
			})
			if err != nil {
				return err
			}
			return app.printResult(cmd, preview, func() string {
				var b strings.Builder
				fmt.Fprintf(&b, "Team plan for %s (blueprint=%s concurrency=%d)\n", preview.WorkItemID, preview.Blueprint, preview.Concurrency)
				for i, wave := range preview.Waves {
					fmt.Fprintf(&b, "  wave %d: %s\n", i+1, strings.Join(wave, ", "))
				}
				return strings.TrimRight(b.String(), "\n")
			})
		},
	}
	planCmd.Flags().StringVar(&planWI, "work-item", "", "WorkItem ID (defaults to active)")
	planCmd.Flags().IntVar(&planConc, "concurrency", 3, "Max concurrent agent nodes")

	var runWI, teamRunIDFlag, runProvider, runBaseRef string
	var runConc, runTimeoutSec int
	var runWorktree, runSnapshot, runIgnoreConc bool
	runCmd := &cobra.Command{
		Use:   "run",
		Short: "Execute a WorkItem DAG concurrently with ownership checks and Merge Gate",
		RunE: func(cmd *cobra.Command, _ []string) error {
			wiID := runWI
			if wiID == "" {
				active, err := app.Workflow.GetActiveWorkItem(cmd.Context(), app.Workspace)
				if err != nil || active == nil {
					return fmt.Errorf("provide --work-item or create an active work item first")
				}
				wiID = active.ID
			}
			res, err := app.newTeamService().Run(cmd.Context(), scheduler.TeamRunInput{
				WorkspaceRoot:       app.Workspace,
				WorkItemID:          wiID,
				RunID:               teamRunIDFlag,
				Provider:            runProvider,
				Concurrency:         runConc,
				IgnoreConcurrency:   runIgnoreConc,
				UseWorktree:         runWorktree,
				BaseRef:             runBaseRef,
				PreMutationSnapshot: runSnapshot,
				TurnTimeout:         time.Duration(runTimeoutSec) * time.Second,
			})
			if err != nil {
				return err
			}
			return app.printResult(cmd, res, func() string {
				return fmt.Sprintf("team run %s finished: ok=%v status=%s note=%s", res.Run.ID, res.OK, res.Run.Status, res.FinalNote)
			})
		},
	}
	runCmd.Flags().StringVar(&runWI, "work-item", "", "WorkItem ID (defaults to active)")
	runCmd.Flags().StringVar(&teamRunIDFlag, "run-id", "", "Optional pre-allocated Run ID")
	runCmd.Flags().StringVar(&runProvider, "provider", "codex", "codex|claude")
	runCmd.Flags().IntVar(&runConc, "concurrency", 3, "Max concurrent agent nodes")
	runCmd.Flags().BoolVar(&runIgnoreConc, "ignore-concurrency", false, "Bypass global/per-workspace execution concurrency limits")
	runCmd.Flags().BoolVar(&runWorktree, "worktree", false, "Isolate editable nodes in dedicated git worktrees")
	runCmd.Flags().StringVar(&runBaseRef, "base-ref", "HEAD", "Base git ref for --worktree")
	runCmd.Flags().BoolVar(&runSnapshot, "snapshot", false, "Capture pre-mutation git snapshot before editable nodes")
	runCmd.Flags().IntVar(&runTimeoutSec, "timeout-sec", 900, "Per-node timeout in seconds")

	var retryRunID, retryNextRunID, retryProvider string
	var retryConc int
	var retryForce, retryDryRun, retryWorktree, retryIgnoreConc bool
	retryCmd := &cobra.Command{
		Use:   "retry-blocked",
		Short: "Re-run only blocked/failed nodes from a prior Team run, seeding completed upstream nodes",
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := app.newTeamService().RetryBlocked(cmd.Context(), scheduler.TeamRetryInput{
				WorkspaceRoot:     app.Workspace,
				RunID:             retryRunID,
				NextRunID:         retryNextRunID,
				Provider:          retryProvider,
				Concurrency:       retryConc,
				IgnoreConcurrency: retryIgnoreConc,
				UseWorktree:       retryWorktree,
				Force:             retryForce,
				DryRun:            retryDryRun,
			})
			if err != nil {
				return err
			}
			return app.printResult(cmd, res, func() string {
				return fmt.Sprintf("team retry-blocked %s: ok=%v seeded=%d note=%s", res.Run.ID, res.OK, res.SeededCount, res.FinalNote)
			})
		},
	}
	retryCmd.Flags().StringVar(&retryRunID, "run", "", "Prior Team Run ID")
	retryCmd.Flags().StringVar(&retryNextRunID, "next-run-id", "", "Optional pre-allocated ID for the retry run")
	retryCmd.Flags().StringVar(&retryProvider, "provider", "", "Optional provider override (codex|claude)")
	retryCmd.Flags().IntVar(&retryConc, "concurrency", 3, "Max concurrent agent nodes")
	retryCmd.Flags().BoolVar(&retryWorktree, "worktree", false, "Isolate editable nodes in worktrees")
	retryCmd.Flags().BoolVar(&retryForce, "force", false, "Override repeated-block instability guard")
	retryCmd.Flags().BoolVar(&retryIgnoreConc, "ignore-concurrency", false, "Bypass global/per-workspace execution concurrency limits")
	retryCmd.Flags().BoolVar(&retryDryRun, "dry-run", false, "Preview seeded and retried nodes without invoking models")
	_ = retryCmd.MarkFlagRequired("run")

	teamCmd.AddCommand(planCmd, runCmd, retryCmd)
	return teamCmd
}

func formatWorktreeSweep(result scheduler.WorktreeSweepResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "dry-run=%t candidates=%d removed=%d freedBytes=%d stripped=%d skipped=%d errors=%d", result.DryRun, len(result.Candidates), result.Removed, result.FreedBytes, result.StrippedCount, len(result.Skipped), len(result.Errors))
	for _, path := range result.Candidates {
		fmt.Fprintf(&b, "\ncandidate %s", path)
	}
	for _, item := range result.Skipped {
		path := item.Path
		if path == "" {
			path = item.WorkspacePath
		}
		fmt.Fprintf(&b, "\nskipped %s (%s)", path, item.Reason)
		if item.WorkItemID != "" {
			fmt.Fprintf(&b, " [%s]", item.WorkItemID)
		}
		if len(item.IgnoredFiles) > 0 {
			fmt.Fprintf(&b, " ignored=%q", item.IgnoredFiles)
		}
	}
	for _, e := range result.Errors {
		path := e.Path
		if path == "" {
			path = e.WorkspacePath
		}
		fmt.Fprintf(&b, "\nerror %s (%s) %s", path, e.Code, e.Detail)
	}
	return b.String()
}
