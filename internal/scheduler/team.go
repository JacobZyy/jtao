package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/verifyenv"
	"github.com/JacobZyy/jtao/internal/workflow"
)

const (
	defaultTeamConcurrency      = 3
	unstableBlockedRunThreshold = 2
)

// TeamRunInput configures a multi-role concurrent DAG execution on a WorkItem.
type TeamRunInput struct {
	WorkspaceRoot       string
	WorkItemID          string
	RunID               string // Optional pre-allocated Run ID (auto-generated if empty)
	Provider            string // codex | claude
	Concurrency         int
	IgnoreConcurrency   bool // Bypass global/per-workspace execution concurrency limits
	UseWorktree         bool // Isolate every editable node in its own git worktree
	DisableAutoWorktree bool // Opt out of automatic worktree isolation for parallel writers
	BaseRef             string
	PreMutationSnapshot bool
	TurnTimeout         time.Duration
	RunnerOverride      runner.AgentRunner // Optional injection for tests
}

// TeamRetryInput retries only blocked/failed nodes from a prior Team run.
type TeamRetryInput struct {
	WorkspaceRoot     string
	RunID             string // Prior Team Run ID to retry
	NextRunID         string // Optional pre-allocated ID for the newly spawned retry run
	Provider          string
	Concurrency       int
	IgnoreConcurrency bool
	UseWorktree       bool
	Force             bool // Override instability guard after repeated blocked runs
	DryRun            bool
	TurnTimeout       time.Duration
	RunnerOverride    runner.AgentRunner
}

// TeamPlanPreview previews DAG scheduling waves and ownership checks with zero model calls.
type TeamPlanPreview struct {
	WorkItemID  string              `json:"workItemId"`
	Title       string              `json:"title"`
	Blueprint   string              `json:"blueprint"`
	Concurrency int                 `json:"concurrency"`
	Waves       [][]string          `json:"waves"`
	Nodes       []workflow.TaskNode `json:"nodes"`
}

// TeamNodeRun captures the execution result of a single node inside a Team run.
type TeamNodeRun struct {
	owners            map[string]bool
	stale             []workflow.TaskNode
	human             bool
	protected         bool
	persistedStatus   workflow.NodeStatus
	updatedAt         string
	NodeID            string                 `json:"nodeId"`
	NodeKind          workflow.NodeKind      `json:"nodeKind"`
	Role              string                 `json:"role"`
	CanEditFiles      bool                   `json:"canEditFiles"`
	OwnedPathPrefixes []string               `json:"ownedPathPrefixes,omitempty"`
	Status            string                 `json:"status"` // done | blocked | failed | skipped
	AutoCompleted     bool                   `json:"autoCompleted,omitempty"`
	Seeded            bool                   `json:"seeded,omitempty"`
	Reason            string                 `json:"reason,omitempty"`
	FilesTouched      []string               `json:"filesTouched,omitempty"`
	ReceiptIDs        []string               `json:"receiptIds,omitempty"`
	SnapshotRef       string                 `json:"snapshotRef,omitempty"`
	Worktree          *runner.WorktreeHandle `json:"worktree,omitempty"`
	Handoff           *workflow.NodeHandoff  `json:"handoff,omitempty"`
	MergeGate         *MergeGateResult       `json:"mergeGate,omitempty"`
	ElapsedMs         int64                  `json:"elapsedMs"`
}

// TeamRunResult summarizes a completed or blocked Team DAG execution.
type TeamRunResult struct {
	OK          bool              `json:"ok"`
	Run         RunRecord         `json:"run"`
	WorkItem    workflow.WorkItem `json:"workItem"`
	NodeRuns    []TeamNodeRun     `json:"nodeRuns"`
	BlockedIDs  []string          `json:"blockedIds,omitempty"`
	SeededCount int               `json:"seededCount,omitempty"`
	FinalNote   string            `json:"finalNote"`
}

// TeamService executes concurrent multi-role WorkItem DAGs with ownership and Merge Gate guards.
type TeamService struct {
	Workflow *workflow.SQLiteService
	Memory   MemoryPort // Optional
	Worktree runner.WorktreeManager
}

var teamNodeOutputSchema = []byte(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["status", "summary", "findings", "blockers", "filesTouched", "nextSteps", "evidenceRefs"],
  "properties": {
    "status": { "type": "string", "enum": ["pass", "blocked", "needs-input", "fail"] },
    "summary": { "type": "string" },
    "findings": { "type": "array", "items": { "type": "string" } },
    "blockers": { "type": "array", "items": { "type": "string" } },
    "filesTouched": { "type": "array", "items": { "type": "string" } },
    "nextSteps": { "type": "array", "items": { "type": "string" } },
    "evidenceRefs": {
      "type": "array",
      "description": "Strict ASCII scheme:value evidence references only (e.g. file:path/to/file, receipt:<id>, artifact:<id>). Never include natural language, command execution summaries, Chinese fullwidth colons (：), or placeholders; omit verifySpec receipts because the runner injects them automatically.",
      "items": {
        "type": "string",
        "description": "Strict ASCII scheme:value reference (e.g. file:path/to/file, receipt:<id>); never free text or command output."
      }
    }
  }
}`)

// Plan validates DAG ownership rules and computes parallel execution waves without calling any model.
func (s *TeamService) Plan(ctx context.Context, in TeamRunInput) (TeamPlanPreview, error) {
	detail, err := s.Workflow.GetWorkItem(ctx, in.WorkspaceRoot, in.WorkItemID)
	if err != nil {
		return TeamPlanPreview{}, err
	}
	if detail == nil {
		return TeamPlanPreview{}, fmt.Errorf("work item not found: %s", in.WorkItemID)
	}
	if err := AssertEditableParallelOwnership(*detail); err != nil {
		return TeamPlanPreview{}, err
	}
	conc := in.Concurrency
	if conc <= 0 {
		conc = defaultTeamConcurrency
	}
	return TeamPlanPreview{
		WorkItemID:  detail.ID,
		Title:       detail.Title,
		Blueprint:   detail.Blueprint,
		Concurrency: conc,
		Waves:       computeExecutionWaves(*detail),
		Nodes:       detail.Nodes,
	}, nil
}

// Run dispatches all nodes in a WorkItem DAG concurrently using a bounded goroutine pool.
func (s *TeamService) Run(ctx context.Context, in TeamRunInput) (TeamRunResult, error) {
	return s.runWithSeeds(ctx, in, nil, nil)
}

// RetryBlocked replays only blocked/failed nodes (and their downstream dependents) from a prior Team run,
// seeding all previously completed nodes and guarding against blind repeated retries.
func (s *TeamService) RetryBlocked(ctx context.Context, in TeamRetryInput) (TeamRunResult, error) {
	db, err := s.Workflow.DB(ctx, in.WorkspaceRoot)
	if err != nil {
		return TeamRunResult{}, err
	}
	prior, err := loadRun(ctx, db, in.RunID)
	if err != nil {
		return TeamRunResult{}, err
	}
	if prior == nil {
		return TeamRunResult{}, fmt.Errorf("prior team run not found: %s", in.RunID)
	}
	if prior.Mode != "team" {
		return TeamRunResult{}, fmt.Errorf("run %s is mode=%s, not team", in.RunID, prior.Mode)
	}

	priorTurns, err := loadRunTurns(ctx, db, prior.ID)
	if err != nil {
		return TeamRunResult{}, err
	}

	detail, err := s.Workflow.GetWorkItem(ctx, in.WorkspaceRoot, prior.WorkItemID)
	if err != nil || detail == nil {
		return TeamRunResult{}, fmt.Errorf("work item not found: %s", prior.WorkItemID)
	}

	// Identify blocked/failed nodes and seed completed nodes.
	blockedSet := make(map[string]bool)
	seeds := make(map[string]TeamNodeRun)
	for _, n := range detail.Nodes {
		if n.Status == workflow.NodeBlocked || n.Status == workflow.NodeFailed {
			blockedSet[n.ID] = true
		}
	}
	last := map[string]TurnRecord{}
	for _, t := range priorTurns {
		last[t.NodeID] = t
	}
	replay := map[string]*teamReplay{}
	for _, n := range detail.Nodes {
		t := last[n.ID]
		if blockedSet[n.ID] || t.Outcome == OutcomeHumanGate || t.Outcome == OutcomeBlocked || t.Outcome == OutcomeFailed {
			blockedSet[n.ID] = true
			h := n.Handoff
			if h == nil {
				continue
			}
			business := n.NodeKind == workflow.NodeKindVerify && t.FailureClass == FailureVerify
			if n.NodeKind == workflow.NodeKindVerify && !business && len(t.ReceiptIDs) > 0 {
				rec, e := s.Workflow.GetReceipt(ctx, in.WorkspaceRoot, t.ReceiptIDs[0])
				business = e == nil && rec != nil && rec.FailureKind == verifyenv.Business
			}
			if business || (n.NodeKind == workflow.NodeKindReview && h.ReviewVerdict != nil && h.ReviewVerdict.Verdict == "changes-requested") {
				owners, e := remediationOwners(detail.Nodes, detail.Edges, n.ID, h)
				if e != nil {
					return TeamRunResult{}, e
				}
				for owner := range owners {
					blockedSet[owner] = true
					if replay[owner] == nil {
						replay[owner] = &teamReplay{}
					}
					replay[owner].assign(h, prior.TeamWorktrees[owner])
				}
				replay[n.ID] = &teamReplay{failed: h, owners: owners}
			}
		}
	}
	if len(blockedSet) == 0 {
		return TeamRunResult{}, fmt.Errorf("run %s has no blocked or failed nodes to retry", prior.ID)
	}

	// Expand blocked set to all transitive downstream dependents so merge gates re-run too.
	expandDownstream(detail.Edges, blockedSet)

	// Instability guard: check if any blocked node failed in >= unstableBlockedRunThreshold consecutive prior team runs.
	if !in.Force {
		repeatNodes, err := detectRepeatedBlockedNodes(ctx, db, prior.WorkItemID, blockedSet)
		if err == nil && len(repeatNodes) > 0 {
			return TeamRunResult{}, fmt.Errorf(
				"guard: refusing blind retry-blocked for workItem %s — node(s) %s blocked repeatedly (>=%d runs); inspect blockers or pass --force",
				prior.WorkItemID, strings.Join(repeatNodes, ", "), unstableBlockedRunThreshold,
			)
		}
	}

	// Build seeds for all completed non-blocked nodes.
	nodeByID := make(map[string]workflow.TaskNode, len(detail.Nodes))
	for _, n := range detail.Nodes {
		nodeByID[n.ID] = n
	}
	for _, t := range last {
		if blockedSet[t.NodeID] {
			continue
		}
		n, exists := nodeByID[t.NodeID]
		if !exists {
			continue
		}
		if n.Status == workflow.NodeDone || n.Status == workflow.NodeSkipped || t.Outcome == OutcomeSuccess {
			seedStatus := "done"
			if n.Status == workflow.NodeSkipped {
				seedStatus = string(workflow.NodeSkipped)
			}
			seeds[t.NodeID] = TeamNodeRun{
				persistedStatus:   n.Status,
				updatedAt:         n.UpdatedAt,
				NodeID:            n.ID,
				NodeKind:          n.NodeKind,
				Role:              n.Role,
				CanEditFiles:      n.CanEditFiles,
				OwnedPathPrefixes: n.OwnedPathPrefixes,
				Status:            seedStatus,
				Seeded:            true,
				Worktree:          prior.TeamWorktrees[n.ID],
				FilesTouched:      t.FilesTouched,
				ReceiptIDs:        t.ReceiptIDs,
				Handoff:           n.Handoff,
				Reason:            "seeded from prior completed run " + prior.ID,
			}
		}
	}

	if in.DryRun {
		var retryIDs []string
		for id := range blockedSet {
			retryIDs = append(retryIDs, id)
		}
		sort.Strings(retryIDs)
		return TeamRunResult{
			OK:          true,
			Run:         *prior,
			WorkItem:    detail.WorkItem,
			SeededCount: len(seeds),
			FinalNote:   fmt.Sprintf("dry-run retry-blocked: seeded=%d retry=%v", len(seeds), retryIDs),
		}, nil
	}

	// Reset blocked/downstream nodes in workflow.db back to pending so they can be re-claimed cleanly.
	resetExpected := make(map[string]nodeResetExpectation, len(blockedSet))
	for id := range blockedSet {
		n, ok := nodeByID[id]
		if !ok {
			return TeamRunResult{}, fmt.Errorf("blocked node %s missing from work item %s", id, prior.WorkItemID)
		}
		if !workflow.IsResettableNodeStatus(n.Status) || strings.TrimSpace(n.ExecutionToken) != "" {
			return TeamRunResult{}, fmt.Errorf("node %s holds an active claim (status=%s) and cannot be reset", id, n.Status)
		}
		resetExpected[id] = nodeResetExpectation{Status: n.Status, UpdatedAt: n.UpdatedAt}
	}
	if err := resetNodesForRetry(ctx, db, prior.WorkItemID, resetExpected); err != nil {
		return TeamRunResult{}, err
	}

	provider := strings.TrimSpace(in.Provider)
	if provider == "" {
		provider = prior.Provider
	}
	return s.runWithSeeds(ctx, TeamRunInput{
		WorkspaceRoot:     in.WorkspaceRoot,
		WorkItemID:        prior.WorkItemID,
		RunID:             in.NextRunID,
		Provider:          provider,
		Concurrency:       in.Concurrency,
		IgnoreConcurrency: in.IgnoreConcurrency,
		UseWorktree:       in.UseWorktree,
		TurnTimeout:       in.TurnTimeout,
		RunnerOverride:    in.RunnerOverride,
	}, seeds, replay)
}

func (s *TeamService) runWithSeeds(ctx context.Context, in TeamRunInput, seeds map[string]TeamNodeRun, replay map[string]*teamReplay) (TeamRunResult, error) {
	detail, err := s.Workflow.GetWorkItem(ctx, in.WorkspaceRoot, in.WorkItemID)
	if err != nil {
		return TeamRunResult{}, err
	}
	if detail == nil {
		return TeamRunResult{}, fmt.Errorf("work item not found: %s", in.WorkItemID)
	}
	if detail.Status == workflow.WorkCancelled {
		return TeamRunResult{}, fmt.Errorf("work item %s is cancelled", detail.ID)
	}
	if err := AssertEditableParallelOwnership(*detail); err != nil {
		return TeamRunResult{}, err
	}

	ag, provider, err := resolveTeamRunner(in)
	if err != nil {
		return TeamRunResult{}, err
	}
	if in.RunnerOverride == nil {
		if check := ag.CheckReadiness(); !check.OK {
			return TeamRunResult{}, fmt.Errorf("provider readiness failed: %s", check.Reason)
		}
	}

	conc := in.Concurrency
	if conc <= 0 {
		conc = defaultTeamConcurrency
	}

	db, err := s.Workflow.DB(ctx, in.WorkspaceRoot)
	if err != nil {
		return TeamRunResult{}, err
	}

	runID := strings.TrimSpace(in.RunID)
	if runID == "" {
		runID = newRunID("run:team")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	run := RunRecord{
		ID:            runID,
		WorkItemID:    detail.ID,
		Mode:          "team",
		Provider:      provider,
		Status:        "running",
		MaxIterations: len(detail.Nodes),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := insertRun(ctx, db, run); err != nil {
		return TeamRunResult{}, fmt.Errorf("create team run: %w", err)
	}

	lease, err := AcquireLease(ctx, db, "workitem:"+detail.ID, run.ID)
	if err != nil {
		run.Status = "failed"
		run.SummaryText = err.Error()
		_ = updateRun(ctx, db, run)
		return TeamRunResult{Run: run, WorkItem: detail.WorkItem}, err
	}
	defer releaseWorkerLease(lease, in.WorkspaceRoot, detail.ID)

	slot, proceed, waitNote := waitForExecutionSlot(ctx, db, &run, in.WorkspaceRoot, in.IgnoreConcurrency, nil, nil)
	if !proceed {
		persistCtx := context.WithoutCancel(ctx)
		run.SummaryText = waitNote
		run.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		_ = updateRun(persistCtx, db, run)
		return TeamRunResult{
			OK:        false,
			Run:       run,
			WorkItem:  detail.WorkItem,
			FinalNote: waitNote,
		}, nil
	}
	defer slot.Release()

	sessionID := ""
	if s.Memory != nil {
		sessionID, _ = s.Memory.EnsureSession(ctx, in.WorkspaceRoot, run.ID, provider, detail.Objective, detail.ID)
	}

	baseTree, err := freezeBase(ctx, db, in.WorkspaceRoot, detail.ID, nil)
	if err != nil {
		run.Status, run.SummaryText = "blocked", err.Error()
		_ = updateRun(context.WithoutCancel(ctx), db, run)
		return TeamRunResult{Run: run}, err
	}
	scope := reviewScope{root: in.WorkspaceRoot, base: baseTree, objective: detail.Objective, contextRefs: detail.ContextRefs, edges: detail.Edges}
	depsByNode := make(map[string][]string, len(detail.Nodes))
	nodeByID := make(map[string]workflow.TaskNode, len(detail.Nodes))
	for _, n := range detail.Nodes {
		nodeByID[n.ID] = n
	}
	for _, e := range detail.Edges {
		depsByNode[e.ToNodeID] = append(depsByNode[e.ToNodeID], e.FromNodeID)
	}

	// Automatically enable per-node worktrees if multiple editable nodes can execute in the same wave.
	autoWorktree := !in.DisableAutoWorktree && hasParallelEditableWave(*detail)

	completed := make(map[string]TeamNodeRun, len(detail.Nodes))
	pending := make(map[string]workflow.TaskNode, len(detail.Nodes))
	if replay == nil {
		replay = map[string]*teamReplay{}
	}
	for _, n := range detail.Nodes {
		if replay[n.ID] == nil {
			replay[n.ID] = &teamReplay{}
		}
	}
	seededCount := 0
	for _, n := range detail.Nodes {
		if seed, ok := seeds[n.ID]; ok {
			completed[n.ID] = seed
			seededCount++
			continue
		}
		if n.Status == workflow.NodeDone || n.Status == workflow.NodeSkipped {
			completed[n.ID] = TeamNodeRun{
				persistedStatus:   n.Status,
				updatedAt:         n.UpdatedAt,
				NodeID:            n.ID,
				NodeKind:          n.NodeKind,
				Role:              n.Role,
				CanEditFiles:      n.CanEditFiles,
				OwnedPathPrefixes: n.OwnedPathPrefixes,
				Status:            string(n.Status),
				Seeded:            true,
				Handoff:           n.Handoff,
			}
			seededCount++
			continue
		}
		pending[n.ID] = n
	}

	type doneEvent struct {
		nodeID string
		result TeamNodeRun
	}
	doneCh := make(chan doneEvent, len(detail.Nodes))
	inFlight := 0
	var claimMu sync.Mutex
	iterCounter := 0

	humanGate := false
	protectedVeto := false
	retryPending := false
	stopDetected := false
	stopReason := ""
	var dispatchErr error
	for len(pending) > 0 || inFlight > 0 {
		if !stopDetected {
			if ctx.Err() != nil {
				stopDetected = true
				stopReason = "context-cancelled"
			} else if latest, _ := loadRun(ctx, db, run.ID); latest != nil && latest.StopRequested {
				stopDetected = true
				stopReason = latest.StopReason
			}
		}

		startedAny := false
		if !stopDetected && !retryPending && !humanGate && !protectedVeto {
			shortCircuited, err := s.shortCircuitUnchangedReviews(ctx, db, &claimMu, in, run.ID, detail, scope, depsByNode, completed, pending, replay, &iterCounter)
			if err != nil {
				dispatchErr = err
				protectedVeto = true
			}
			if shortCircuited {
				humanGate = true
			}
		}
		if !stopDetected && !retryPending && !humanGate && !protectedVeto {
			// Launch all dependency-satisfied pending nodes up to concurrency bound.
			var launchIDs []string
			wait := deferredVerifiers(pending, replay, detail.Edges)
			for id, n := range pending {
				if n.NodeKind == workflow.NodeKindVerify && wait[id] {
					continue
				}
				if ancestorsReady(id, depsByNode, completed) {
					launchIDs = append(launchIDs, id)
				}
			}
			sort.Slice(launchIDs, func(i, j int) bool {
				return pending[launchIDs[i]].OrderIndex < pending[launchIDs[j]].OrderIndex
			})

			for _, id := range launchIDs {
				if inFlight >= conc {
					break
				}
				node := pending[id]
				delete(pending, id)
				startedAny = true
				inFlight++
				iterCounter++
				iterNum := iterCounter

				var upstream []TeamNodeRun
				for _, depID := range depsByNode[id] {
					upstream = append(upstream, completed[depID])
				}

				nodeScope, ancestors := scope.ancestors(replay[id].projectionID(id), depsByNode, detail.Nodes, completed)
				go func(n workflow.TaskNode, deps []TeamNodeRun, iteration int) {
					res := s.executeTeamNode(ctx, db, &claimMu, in, run.ID, sessionID, ag, n, deps, iteration, in.UseWorktree || autoWorktree, nodeScope, ancestors, *replay[n.ID])
					doneCh <- doneEvent{nodeID: n.ID, result: res}
				}(node, upstream, iterNum)
			}
		}

		if inFlight > 0 {
			ev := <-doneCh
			inFlight--
			completed[ev.nodeID] = ev.result
			if ev.result.Status == "done" || ev.result.Status == "skipped" {
				replay[ev.nodeID].failed = nil
				replay[ev.nodeID].owners = nil
			}
			humanGate = humanGate || ev.result.human
			protectedVeto = protectedVeto || ev.result.protected
			retryPending = retryPending || len(ev.result.owners) > 0 || len(ev.result.stale) > 0
			if inFlight == 0 && retryPending && !stopDetected && !humanGate && !protectedVeto {
				if err := reopenTeamNodes(ctx, db, detail, completed, pending, replay); err != nil {
					run.Status = "blocked"
					run.SummaryText = err.Error()
					_ = updateRun(context.WithoutCancel(ctx), db, run)
					return TeamRunResult{Run: run}, err
				}
				retryPending = false
			}
			run.CurrentIteration = len(completed)
			run.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			_ = updateRun(context.WithoutCancel(ctx), db, run)
			continue
		}
		if stopDetected || humanGate || protectedVeto {
			break
		}
		if !startedAny && len(pending) > 0 {
			// Unresolvable dependency cycle fallback (defensive).
			for id, n := range pending {
				completed[id] = TeamNodeRun{
					NodeID:   id,
					NodeKind: n.NodeKind,
					Role:     n.Role,
					Status:   "blocked",
					Reason:   "unresolved dependency cycle",
				}
			}
			break
		}
	}

	// Assemble ordered NodeRuns and overall verdict.
	nodeRuns := make([]TeamNodeRun, 0, len(detail.Nodes))
	var blockedIDs []string
	for _, n := range detail.Nodes {
		nr, ok := completed[n.ID]
		if !ok {
			continue
		}
		nodeRuns = append(nodeRuns, nr)
		if nr.Status == "blocked" || nr.Status == "failed" {
			blockedIDs = append(blockedIDs, nr.NodeID)
		}
	}

	persistCtx := context.WithoutCancel(ctx)
	allOK := dispatchErr == nil && !stopDetected && len(blockedIDs) == 0 && len(pending) == 0
	run.CurrentIteration = len(completed)
	if dispatchErr != nil {
		run.Status = "blocked"
		run.SummaryText = dispatchErr.Error()
	} else if stopDetected {
		run.Status = "stopped"
		run.StopRequested = true
		if stopReason != "" {
			run.StopReason = stopReason
		}
		run.SummaryText = "team DAG stopped by control request: " + run.StopReason
	} else if allOK {
		run.Status = "done"
		run.SummaryText = fmt.Sprintf("team DAG completed cleanly (%d nodes, %d seeded)", len(nodeRuns), seededCount)
	} else {
		var details []string
		for _, nr := range nodeRuns {
			if nr.Status != "blocked" && nr.Status != "failed" {
				continue
			}
			if reason := strings.TrimSpace(nr.Reason); reason != "" {
				details = append(details, fmt.Sprintf("%s (%s)", nr.NodeID, reason))
			} else {
				details = append(details, nr.NodeID)
			}
		}
		run.Status = "blocked"
		if humanGate {
			run.Status = "human-gate"
		}
		run.SummaryText = fmt.Sprintf("team DAG blocked on node(s): %s", strings.Join(details, "; "))
	}
	// All workers have returned. Serialize removals (they share Git's integration
	// lock) and keep every checkout when the DAG is resumable.
	for i := range nodeRuns {
		node := &nodeRuns[i]
		if node.Seeded || node.Worktree == nil {
			continue
		}
		wt := *node.Worktree
		if wt.CleanupReason != "setup-failed" && wt.CleanupReason != "prepare-failed" {
			wt, _ = s.Worktree.FinalizeWithOptions(in.WorkspaceRoot, wt, runner.WorktreeCleanupOptions{Status: run.Status, AllowNoOutput: true})
		}
		node.Worktree = &wt
		if run.TeamWorktrees == nil {
			run.TeamWorktrees = make(map[string]*runner.WorktreeHandle)
		}
		run.TeamWorktrees[node.NodeID] = &wt
		if err := saveTeamWorktree(persistCtx, db, run.ID, node.NodeID, &wt); err != nil {
			return TeamRunResult{Run: run}, err
		}
	}
	run.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	_ = updateRun(persistCtx, db, run)

	if s.Memory != nil && sessionID != "" {
		_ = s.Memory.Checkpoint(persistCtx, in.WorkspaceRoot, sessionID, detail.ID, run.Status, run.SummaryText, nil, nil)
	}

	updatedDetail, _ := s.Workflow.GetWorkItem(persistCtx, in.WorkspaceRoot, detail.ID)
	wi := detail.WorkItem
	if updatedDetail != nil {
		wi = updatedDetail.WorkItem
	}

	return TeamRunResult{
		OK:          allOK,
		Run:         run,
		WorkItem:    wi,
		NodeRuns:    nodeRuns,
		BlockedIDs:  blockedIDs,
		SeededCount: seededCount,
		FinalNote:   run.SummaryText,
	}, dispatchErr
}

func (s *TeamService) executeTeamNode(
	ctx context.Context,
	db *sql.DB,
	claimMu *sync.Mutex,
	in TeamRunInput,
	runID string,
	sessionID string,
	ag runner.AgentRunner,
	node workflow.TaskNode,
	upstream []TeamNodeRun,
	iteration int,
	useWorktreeForEditable bool,
	scope reviewScope,
	ancestors []workflow.TaskNode,
	replay teamReplay,
) TeamNodeRun {
	start := time.Now()
	base := TeamNodeRun{
		NodeID:            node.ID,
		NodeKind:          node.NodeKind,
		Role:              node.Role,
		CanEditFiles:      node.CanEditFiles,
		OwnedPathPrefixes: node.OwnedPathPrefixes,
	}

	// Claim node safely under mutex so SQLite single-writer tx stays clean across goroutines.
	claimMu.Lock()
	claimed, claimErr := s.Workflow.ClaimNode(ctx, in.WorkspaceRoot, in.WorkItemID, node.ID)
	claimMu.Unlock()
	if claimErr != nil || claimed == nil {
		base.Status = "blocked"
		base.protected = true
		base.Reason = fmt.Sprintf("failed to claim node %s: %v", node.ID, claimErr)
		return base
	}

	turn := TurnRecord{
		ID:         newRunID("turn"),
		RunID:      runID,
		WorkItemID: in.WorkItemID,
		NodeID:     node.ID,
		Iteration:  iteration,
		PhaseState: "started",
		StartedAt:  start.UTC().Format(time.RFC3339Nano),
	}
	claimMu.Lock()
	_ = recordTurnStart(ctx, db, turn)
	claimMu.Unlock()

	finishAndSubmit := func(status, submitStatus, reason string, handoff *workflow.NodeHandoff, filesTouched, receiptIDs []string, outcome Outcome, failureClass string) TeamNodeRun {
		base.Status = status
		base.Reason = reason
		base.Handoff = handoff
		base.FilesTouched = filesTouched
		base.ReceiptIDs = receiptIDs
		base.ElapsedMs = time.Since(start).Milliseconds()

		receiptID := ""
		if len(receiptIDs) > 0 {
			receiptID = receiptIDs[0]
		}
		var agentRefs []string
		if handoff != nil {
			agentRefs = handoff.EvidenceRefs
		}
		sanitized := sanitizeEvidenceRefsForSubmit(agentRefs, receiptIDs)
		refs := sanitized.Refs
		if note := recordDroppedEvidenceRefs(node.ID, sanitized.DroppedFreeText); note != "" && handoff != nil {
			handoff.Findings = append(handoff.Findings, note)
		}
		if handoff != nil {
			handoff.EvidenceRefs = refs
		}
		if len(refs) == 0 && submitStatus == "pass" {
			refs = []string{"note:team-" + node.ID}
		}

		claimMu.Lock()
		submission := workflow.SubmitNodeResultInput{
			DisableInPlaceRetry: true,
			WorkspaceRoot:       in.WorkspaceRoot,
			WorkItemID:          in.WorkItemID,
			NodeID:              node.ID,
			ExecutionToken:      claimed.ExecutionToken,
			Status:              submitStatus,
			Summary:             reason,
			ReceiptID:           receiptID,
			EvidenceRefs:        refs,
			Handoff:             handoff,
		}
		if len(base.owners) == 0 && len(base.stale) == 0 {
			if submitStatus == "needs-input" {
				if outcome == OutcomeBlocked {
					outcome = OutcomeHumanGate
				}
				if strings.TrimSpace(failureClass) == "" {
					failureClass = "needs-input"
				}
			}
			if isProtectedTeamFailure(outcome, submitStatus, failureClass, base.protected) {
				base.protected = true
			}
			if outcome == OutcomeHumanGate || submitStatus == "needs-input" {
				base.human = true
			}
		}
		var adv workflow.AdvanceNodeResult
		var advErr error
		if outcome == OutcomeHumanGate || len(base.owners) > 0 || len(base.stale) > 0 {
			submission.Status = "needs-input"
			base.human = base.human || outcome == OutcomeHumanGate
			adv, advErr = s.Workflow.SubmitNodeResult(ctx, submission)
		} else if node.NodeKind == workflow.NodeKindReview && base.AutoCompleted {
			adv, advErr = s.Workflow.SkipReviewNode(ctx, submission, scope.base)
		} else {
			adv, advErr = s.Workflow.SubmitNodeResult(ctx, submission)
		}
		if advErr == nil {
			base.persistedStatus = adv.Node.Status
			base.updatedAt = adv.Node.UpdatedAt
			if adv.Node.Handoff != nil {
				base.Handoff = adv.Node.Handoff
			}
		}
		if advErr == nil && status == "done" && adv.Decision != workflow.DecisionContinue && adv.Decision != workflow.DecisionCompleted {
			advErr = fmt.Errorf("%s", adv.Reason)
		}
		if advErr != nil {
			base.owners = nil
			base.stale = nil
			base.protected = true
			rejectReason := fmt.Sprintf("workflow submit rejected: %v", advErr)
			base.Status = "blocked"
			base.Reason = rejectReason
			outcome = OutcomeBlocked
			failureClass = "runtime-error"
			if handoff != nil {
				handoff.Status = "blocked"
				handoff.Blockers = append(handoff.Blockers, rejectReason)
			}
		}
		if base.Status == "done" && handoff != nil && handoff.Status == "skipped" {
			base.Status = "skipped"
		}
		turn.PhaseState = "completed"
		turn.Outcome = outcome
		turn.FailureClass = DeriveFailureClass(outcome, failureClass)
		turn.Material = outcome == OutcomeSuccess
		turn.ReceiptIDs = receiptIDs
		turn.FilesTouched = filesTouched
		turn.Handoff = handoff
		turn.ElapsedMs = base.ElapsedMs
		turn.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
		_ = recordTurnFinish(ctx, db, turn)
		claimMu.Unlock()
		return base
	}

	execCwd := in.WorkspaceRoot
	if len(scope.writers) > 0 && (node.NodeKind == workflow.NodeKindReview || node.NodeKind == workflow.NodeKindMergeGate || node.NodeKind == workflow.NodeKindVerify) {
		tree, err := runner.ScopedTree(scope.root, scope.writers[0].InitialHead)
		if err != nil {
			return finishAndSubmit("blocked", "blocked", err.Error(), nil, nil, nil, OutcomeBlocked, "runtime-error")
		}
		scope.base = tree
	}
	if len(scope.writers) == 1 && (node.NodeKind == workflow.NodeKindReview || node.NodeKind == workflow.NodeKindVerify || node.NodeKind == workflow.NodeKindMergeGate) {
		execCwd = scope.writers[0].Path
	}
	if node.NodeKind == workflow.NodeKindReview && scope.base != "" {
		tree, err := scope.current()
		if err != nil {
			return finishAndSubmit("blocked", "blocked", err.Error(), nil, nil, nil, OutcomeBlocked, "runtime-error")
		}
		if tree != "" && tree != scope.base {
			if prior := claimed.Node.Handoff; prior != nil && prior.HasRejectedTree(tree) {
				rejected := *prior
				reason := "remediation reverted to previously rejected tree: " + rejected.Summary
				if rejected.TreeHash == tree {
					reason = "remediation left scoped tree unchanged: " + rejected.Summary
				}
				return finishAndSubmit("blocked", "needs-input", reason, &rejected, nil, nil, OutcomeHumanGate, FailureReviewChanges)
			}
			if h := replay.failed; h != nil && h.TreeHash == tree {
				return finishAndSubmit("blocked", "needs-input", "remediation left scoped tree unchanged: "+h.Summary, h, nil, nil, OutcomeHumanGate, FailureReviewChanges)
			}
		}
	} else if h := replay.failed; h != nil {
		tree, err := scope.current()
		if err != nil || tree == "" || tree == h.TreeHash {
			reason := "remediation left scoped tree unchanged: " + h.Summary
			if err != nil {
				reason = err.Error()
			}
			return finishAndSubmit("blocked", "needs-input", reason, h, nil, nil, OutcomeHumanGate, FailureVerify)
		}
	}
	if len(scope.writers) > 1 && (node.NodeKind == workflow.NodeKindVerify || node.NodeKind == workflow.NodeKindReview || node.VerifySpec != nil && node.NodeKind == workflow.NodeKindMergeGate) {
		dir, err := os.MkdirTemp("", "jtao-team-verify-")
		if err == nil {
			defer os.RemoveAll(dir)
			err = checkoutVerificationTree(ctx, scope, dir)
		}
		if err != nil {
			return finishAndSubmit("blocked", "blocked", err.Error(), nil, nil, nil, OutcomeBlocked, "runtime-error")
		}
		execCwd = dir
	}
	var wtHandle *runner.WorktreeHandle
	// Even deterministic merge gates and automatic reviews must satisfy
	// their VerifySpec with an actual host receipt.
	verifyAndFinish := func(handoff *workflow.NodeHandoff, filesTouched []string, reason string) TeamNodeRun {
		var receiptIDs []string
		var failureClass string
		submitStatus := handoff.Status
		if handoff.Status == "skipped" {
			submitStatus = "pass"
		}
		if submitStatus == "pass" && node.VerifySpec != nil {
			verify := hostVerification{
				workflow: s.Workflow, agent: ag, timeout: in.TurnTimeout, offload: s.offloadHook(),
				input: runner.ReceiptExecInput{
					WorkspaceRoot: in.WorkspaceRoot, ExecutionCwd: execCwd, WorkItemID: in.WorkItemID,
					RunID: runID, SessionID: sessionID,
				},
				acquireSlot: func(ctx context.Context) (*ExecutionSlot, error) {
					return AcquireVerifySlot(ctx, runID, in.IgnoreConcurrency, nil)
				},
			}
			check, err := verify.run(ctx, &claimed.Node)
			receiptIDs = check.ids
			handoff.Findings = append(handoff.Findings, verify.findings...)
			if err != nil || !check.OK {
				reason = check.Reason
				if err != nil {
					reason = fmt.Sprintf("verification command execution error: %v", err)
					failureClass = "runtime-error"
				} else if check.environmentError() {
					reason = "verification environment error: " + reason
					failureClass = "environment-error"
				}
				if err == nil && node.NodeKind == workflow.NodeKindVerify && check.FailureKind == verifyenv.Business {
					failureClass = FailureVerify
					handoff.TreeHash = check.Receipt.TreeHash
					reason += "\n" + check.Receipt.OutputExcerpt
				}
				submitStatus = "blocked"
				handoff.Status = "blocked"
				handoff.Summary = reason
				handoff.Blockers = append(handoff.Blockers, reason)
			}
		}

		finalStatus := "done"
		outcome := OutcomeSuccess
		if submitStatus != "pass" {
			finalStatus = "blocked"
			outcome = OutcomeBlocked
		}
		if handoff.ReviewVerdict != nil && handoff.ReviewVerdict.Verdict == "changes-requested" {
			failureClass = FailureReviewChanges
		}
		if failureClass == FailureVerify || failureClass == FailureReviewChanges {
			owners, err := remediationOwners(ancestors, scope.edges, node.ID, handoff)
			switch {
			case err != nil:
				reason = err.Error() + ": " + reason
			case claimed.Node.RetryCount >= claimed.Node.MaxRetries:
				reason = "retries exhausted: " + reason
			case handoff.TreeHash == "":
				reason = "missing remediation tree: " + reason
			default:
				base.owners = owners
				outcome = OutcomeInfraRetry
			}
			if len(base.owners) == 0 {
				outcome = OutcomeHumanGate
			}
		}
		return finishAndSubmit(finalStatus, submitStatus, reason, handoff, filesTouched, receiptIDs, outcome, failureClass)
	}

	// 1. Merge-gate ownership checks are deterministic.
	if node.NodeKind == workflow.NodeKindMergeGate {
		class := "ownership-gate"
		outcome := OutcomeBlocked
		gate := EvaluateMergeGate(node.ParallelGroup, upstream)
		if gate.OK && scope.base != "" {
			tree, err := scope.current()
			if err == nil {
				err = checkApprovals(ancestors, tree, scope.edges)
			}
			if err != nil {
				gate.OK = false
				gate.Question = err.Error()
				class = "approval-gate"
				if stale, ok := err.(*staleApprovals); ok {
					class = "stale-approval"
					if replay.refreshes < maxApprovalRefreshCycles {
						base.stale = stale.nodes
						outcome = OutcomeInfraRetry
					} else {
						outcome = OutcomeHumanGate
						gate.Question += " (refresh limit reached)"
					}
				}
			}
		}
		base.MergeGate = &gate
		handoff := &workflow.NodeHandoff{
			Status:       condStatus(gate.OK, "pass", "blocked"),
			Summary:      condStatus(gate.OK, "Merge gate passed for "+node.ParallelGroup, gate.Question),
			Findings:     gate.MergedFindings,
			FilesTouched: gate.TouchedFiles,
			NextSteps:    gate.MergedNextSteps,
		}
		if !gate.OK {
			handoff.Blockers = []string{gate.Question}
			return finishAndSubmit("blocked", "blocked", gate.Question, handoff, gate.TouchedFiles, nil, outcome, class)
		}
		return verifyAndFinish(handoff, gate.TouchedFiles, "merge gate passed")
	}

	// 2. Cascade block if any upstream dependency failed or blocked.
	for _, dep := range upstream {
		if dep.Status == "blocked" || dep.Status == "failed" {
			msg := fmt.Sprintf("blocked by upstream dependency %s (%s)", dep.NodeID, dep.Status)
			handoff := &workflow.NodeHandoff{Status: "blocked", Summary: msg, Blockers: []string{msg}}
			return finishAndSubmit("blocked", "blocked", msg, handoff, nil, nil, OutcomeBlocked, "")
		}
	}

	if node.NodeKind == workflow.NodeKindVerify && node.VerifySpec != nil {
		base.AutoCompleted = true
		h := &workflow.NodeHandoff{Status: "pass", Summary: "Host verification passed"}
		return verifyAndFinish(h, nil, h.Summary)
	}
	if node.NodeKind == workflow.NodeKindReview {
		h, prompt, err := scope.prepare(node)
		if err == nil && h.Status == "skipped" {
			base.AutoCompleted = true
		} else if err == nil {
			if prior := claimed.Node.Handoff; prior != nil && prior.HasRejectedTree(h.TreeHash) {
				rejected := *prior
				reason := "remediation reverted to previously rejected tree: " + rejected.Summary
				if rejected.TreeHash == h.TreeHash {
					reason = "remediation left scoped tree unchanged: " + rejected.Summary
				}
				return finishAndSubmit("blocked", "needs-input", reason, &rejected, nil, nil, OutcomeHumanGate, FailureReviewChanges)
			}
			if approved := claimed.Node.Handoff.ApprovedReviewFor(h.TreeHash); approved != nil {
				h.ReviewVerdict = approved
				h.Summary = "Reused prior passing review for tree " + h.TreeHash
			} else {
				res, e := runReviewer(ctx, ag, runner.RunTurnInput{
					WorkspaceRoot: in.WorkspaceRoot, ExecutionCwd: execCwd, WorkItemID: in.WorkItemID,
					UserPrompt: prompt, Timeout: in.TurnTimeout, Offload: s.offloadHook(),
				}, h)
				err = e
				if res.TreeAlive {
					base.protected = true
				}
				if res.TimedOut || res.Aborted || res.TreeAlive {
					err = fmt.Errorf("review interrupted")
				}
			}
		}
		if err != nil {
			h = &workflow.NodeHandoff{Status: "blocked", Summary: err.Error()}
		}
		return verifyAndFinish(h, nil, h.Summary)
	}
	// 3. Read-only review auto-complete optimization when upstream produced zero file changes.
	if node.NodeKind != workflow.NodeKindVerify && shouldAutoCompleteReadOnlyReview(node, upstream) {
		base.AutoCompleted = true
		handoff := &workflow.NodeHandoff{
			Status:   "pass",
			Summary:  "Auto-completed read-only review: upstream produced no file changes.",
			Findings: []string{"no-upstream-file-changes"},
		}
		return verifyAndFinish(handoff, nil, "no-upstream-file-changes")
	}

	// 4. Optional pre-mutation snapshot & Git Worktree isolation for editable nodes.
	if node.CanEditFiles {
		if in.PreMutationSnapshot {
			base.SnapshotRef = capturePreMutationSnapshot(in.WorkspaceRoot)
		}
		if replay.worktree != nil {
			wtHandle = replay.worktree
			base.Worktree = wtHandle
			execCwd = wtHandle.Path
			if err := saveTeamWorktree(ctx, db, runID, node.ID, wtHandle); err != nil {
				return finishAndSubmit("blocked", "blocked", err.Error(), nil, nil, nil, OutcomeBlocked, "runtime-error")
			}
		} else if useWorktreeForEditable {
			wt, err := s.Worktree.Prepare(in.WorkspaceRoot, runID+"-"+node.ID, in.BaseRef)
			if wt.Path != "" {
				persistCtx := context.WithoutCancel(ctx)
				base.Worktree = &wt
				if saveErr := saveTeamWorktree(persistCtx, db, runID, node.ID, &wt); saveErr != nil {
					err = saveErr
				}
			}
			if err != nil && wt.Path != "" {
				reason := fmt.Sprintf("prepare team worktree: %v", err)
				return finishAndSubmit("blocked", "blocked", reason, &workflow.NodeHandoff{Status: "blocked", Summary: reason}, nil, nil, OutcomeBlocked, "runtime-error")
			}
			if err == nil {
				wtHandle = &wt
				execCwd = wt.Path
			}
		}
	}

	// 5. Build focused node prompt and execute via unified AgentRunner.
	prompt := buildTeamNodePrompt(node, upstream, scope.contextRefs) + replay.feedback
	turnInput := runner.RunTurnInput{
		WorkspaceRoot: in.WorkspaceRoot,
		ExecutionCwd:  execCwd,
		SessionID:     sessionID,
		WorkItemID:    in.WorkItemID,
		UserPrompt:    prompt,
		OutputSchema:  teamNodeOutputSchema,
		Timeout:       in.TurnTimeout,
		Offload:       s.offloadHook(),
	}
	if node.NodeKind == workflow.NodeKindVerify && !node.CanEditFiles {
		turnInput.SandboxMode = "read-only"
	}
	turnRes, runErr := ag.RunTurn(ctx, turnInput)

	// Detect real files touched in worktree if isolated.
	var realTouched []string
	if wtHandle != nil {
		if changes, err := s.Worktree.DetectChanges(*wtHandle); err == nil {
			realTouched = changes.Files
		}
	}

	if runErr != nil || turnRes.TreeAlive || turnRes.Aborted {
		fc := "runtime-error"
		if turnRes.TreeAlive {
			base.protected = true
			fc = "safety-gate"
		}
		reason := fmt.Sprintf("agent execution error: err=%v timedOut=%v treeAlive=%v aborted=%v", runErr, turnRes.TimedOut, turnRes.TreeAlive, turnRes.Aborted)
		handoff := &workflow.NodeHandoff{Status: "blocked", Summary: reason, Blockers: []string{reason}}
		return finishAndSubmit("blocked", "blocked", reason, handoff, realTouched, nil, OutcomeBlocked, fc)
	}

	var verifyTree string
	if node.NodeKind == workflow.NodeKindVerify && scope.base != "" {
		var err error
		verifyTree, err = runner.ScopedTree(execCwd, "")
		if err != nil {
			return finishAndSubmit("blocked", "blocked", err.Error(), nil, nil, nil, OutcomeBlocked, "runtime-error")
		}
	}
	handoff := parseTeamNodeHandoff(turnRes, realTouched)
	handoff.TreeHash = verifyTree
	filesTouched := mergeUniqueSlice(realTouched, handoff.FilesTouched)

	// Ownership guard directly on single editable node (even before any merge gate).
	if !node.CanEditFiles && len(filesTouched) > 0 {
		msg := fmt.Sprintf("read-only role %s unexpectedly touched file(s): %s", node.Role, strings.Join(filesTouched, ", "))
		handoff.Status = "blocked"
		handoff.Blockers = append(handoff.Blockers, msg)
		return finishAndSubmit("blocked", "blocked", msg, handoff, filesTouched, nil, OutcomeBlocked, "ownership-gate")
	}
	if node.CanEditFiles && len(node.OwnedPathPrefixes) > 0 {
		var violated []string
		for _, f := range filesTouched {
			if !matchesAnyPrefix(normalizeRelPath(f), node.OwnedPathPrefixes) {
				violated = append(violated, f)
			}
		}
		if len(violated) > 0 {
			msg := fmt.Sprintf("node %s violated ownedPathPrefixes %v by editing: %s", node.ID, node.OwnedPathPrefixes, strings.Join(violated, ", "))
			handoff.Status = "blocked"
			handoff.Blockers = append(handoff.Blockers, msg)
			return finishAndSubmit("blocked", "blocked", msg, handoff, filesTouched, nil, OutcomeBlocked, "ownership-gate")
		}
	}

	return verifyAndFinish(handoff, filesTouched, handoff.Summary)
}

func (s *TeamService) offloadHook() runner.OffloadHook {
	if s.Memory == nil {
		return nil
	}
	return s.Memory.StoreArtifact
}

func resolveTeamRunner(in TeamRunInput) (runner.AgentRunner, string, error) {
	if in.RunnerOverride != nil {
		return in.RunnerOverride, in.RunnerOverride.ID(), nil
	}
	provider := strings.TrimSpace(in.Provider)
	if provider == "" {
		provider = "codex"
	}
	ag, err := runner.ResolveRunner(provider)
	return ag, provider, err
}

func shouldAutoCompleteReadOnlyReview(node workflow.TaskNode, upstream []TeamNodeRun) bool {
	if node.CanEditFiles || len(upstream) == 0 {
		return false
	}
	if node.Role != "reviewer" && node.Role != "security-reviewer" {
		return false
	}
	hasEditableUpstream := false
	for _, u := range upstream {
		if u.CanEditFiles {
			hasEditableUpstream = true
		}
		if len(u.FilesTouched) > 0 {
			return false
		}
	}
	return hasEditableUpstream
}

func buildTeamNodePrompt(node workflow.TaskNode, upstream []TeamNodeRun, refs []workflow.ContextRef) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## jtao Team Node `%s` (role=%s)\n\n", node.ID, node.Role)
	fmt.Fprintf(&b, "- Title: %s\n", node.Title)
	if node.Objective != "" {
		fmt.Fprintf(&b, "- Objective: %s\n", node.Objective)
	}
	fmt.Fprintf(&b, "- CanEditFiles: %v\n", node.CanEditFiles)
	if len(node.OwnedPathPrefixes) > 0 {
		fmt.Fprintf(&b, "- OwnedPathPrefixes: %s\n", strings.Join(node.OwnedPathPrefixes, ", "))
	}
	if node.VerifySpec != nil {
		fmt.Fprintf(&b, "- Verification command (host will execute and verify receipt): `%s` (expected exit=%d)\n",
			displayCommand(*node.VerifySpec), node.VerifySpec.ExpectedExitCode)
	}
	b.WriteString(contextPointers(refs, false))
	if len(upstream) > 0 {
		b.WriteString("\n### Upstream Handoffs\n")
		for _, u := range upstream {
			summary := u.Reason
			if u.Handoff != nil && u.Handoff.Summary != "" {
				summary = u.Handoff.Summary
			}
			fmt.Fprintf(&b, "- `%s` (%s · %s): %s (files=%v)\n", u.NodeID, u.Role, u.Status, summary, u.FilesTouched)
		}
	}
	b.WriteString("\nReturn a single JSON handoff object with `status` (pass|blocked|needs-input|fail), `summary`, `findings`, `blockers`, `filesTouched`, `nextSteps`, and `evidenceRefs`.\n")
	b.WriteString(evidenceRefsPromptRule + "\n")
	return b.String()
}

func parseTeamNodeHandoff(res runner.RunTurnResult, realTouched []string) *workflow.NodeHandoff {
	if res.ParsedJSON == nil {
		status := "blocked"
		summary := "agent output missing structured JSON handoff"
		if res.ExitCode != 0 {
			summary = fmt.Sprintf("agent exited with status %d", res.ExitCode)
			if excerpt := turnFailureExcerpt(res); excerpt != "" {
				summary += ": " + excerpt
			}
		}
		return &workflow.NodeHandoff{Status: status, Summary: summary, Blockers: []string{summary}, FilesTouched: realTouched}
	}
	h := &workflow.NodeHandoff{
		Status:       strings.ToLower(strings.TrimSpace(stringField(res.ParsedJSON, "status"))),
		Summary:      strings.TrimSpace(stringField(res.ParsedJSON, "summary")),
		Findings:     stringSliceField(res.ParsedJSON, "findings"),
		Blockers:     stringSliceField(res.ParsedJSON, "blockers"),
		FilesTouched: mergeUniqueSlice(realTouched, stringSliceField(res.ParsedJSON, "filesTouched")),
		NextSteps:    stringSliceField(res.ParsedJSON, "nextSteps"),
		EvidenceRefs: stringSliceField(res.ParsedJSON, "evidenceRefs"),
	}
	if h.Status == "" {
		h.Status = "pass"
	}
	if h.Summary == "" {
		h.Summary = "node finished with status " + h.Status
	}
	return h
}

func computeExecutionWaves(detail workflow.WorkItemDetail) [][]string {
	indegree := make(map[string]int, len(detail.Nodes))
	dependents := make(map[string][]string)
	order := make(map[string]int, len(detail.Nodes))
	for _, n := range detail.Nodes {
		indegree[n.ID] = 0
		order[n.ID] = n.OrderIndex
	}
	for _, e := range detail.Edges {
		indegree[e.ToNodeID]++
		dependents[e.FromNodeID] = append(dependents[e.FromNodeID], e.ToNodeID)
	}

	var waves [][]string
	remaining := len(detail.Nodes)
	for remaining > 0 {
		var wave []string
		for id, deg := range indegree {
			if deg == 0 {
				wave = append(wave, id)
			}
		}
		if len(wave) == 0 {
			break
		}
		sort.Slice(wave, func(i, j int) bool { return order[wave[i]] < order[wave[j]] })
		waves = append(waves, wave)
		for _, id := range wave {
			delete(indegree, id)
			remaining--
			for _, dep := range dependents[id] {
				indegree[dep]--
			}
		}
	}
	return waves
}

func hasParallelEditableWave(detail workflow.WorkItemDetail) bool {
	editableByID := make(map[string]bool, len(detail.Nodes))
	for _, n := range detail.Nodes {
		editableByID[n.ID] = n.CanEditFiles
	}
	for _, wave := range computeExecutionWaves(detail) {
		editableCount := 0
		for _, id := range wave {
			if editableByID[id] {
				editableCount++
			}
		}
		if editableCount > 1 {
			return true
		}
	}
	return false
}

func expandDownstream(edges []workflow.TaskEdge, target map[string]bool) {
	changed := true
	for changed {
		changed = false
		for _, e := range edges {
			if target[e.FromNodeID] && !target[e.ToNodeID] {
				target[e.ToNodeID] = true
				changed = true
			}
		}
	}
}

type nodeResetExpectation struct {
	UpdatedAt string
	Status    workflow.NodeStatus
	Token     string
	Charge    bool
}

func isProtectedTeamFailure(outcome Outcome, submitStatus, failureClass string, treeAlive bool) bool {
	if outcome == OutcomeHumanGate || treeAlive || submitStatus == "needs-input" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(failureClass)) {
	case "ownership-gate", "environment-error", "environment", "permission", "permission-blocked", "needs-input", "safety-gate", "approval-gate", "budget-exhausted":
		return true
	default:
		return false
	}
}

func resetNodesForRetry(ctx context.Context, db *sql.DB, workItemID string, nodes map[string]nodeResetExpectation) error {
	return resetTeamNodes(ctx, db, workItemID, nodes, true)
}

// resetTeamNodes atomically resets nodes to pending using transactional CAS.
// When resetBudgets is true (explicit retry), retry_count is zeroed; automatic
// retries increment charged nodes and retain all other budgets.
func resetTeamNodes(ctx context.Context, db *sql.DB, workItemID string, nodes map[string]nodeResetExpectation, resetBudgets bool) error {
	return resetTeamNodesAt(ctx, db, workItemID, nodes, resetBudgets, time.Now().UTC().Format(time.RFC3339Nano))
}

func resetTeamNodesAt(ctx context.Context, db *sql.DB, workItemID string, nodes map[string]nodeResetExpectation, resetBudgets bool, now string) error {
	if len(nodes) == 0 {
		return nil
	}
	ids := make([]string, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		exp := nodes[id]
		if !workflow.IsResettableNodeStatus(exp.Status) || strings.TrimSpace(exp.Token) != "" {
			return fmt.Errorf("node %s cannot be reset (status=%s, activeClaim=%t)", id, exp.Status, strings.TrimSpace(exp.Token) != "")
		}
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		UPDATE work_items SET status = 'executing', updated_at = ?
		WHERE id = ?
		  AND status IN ('active', 'approved', 'executing', 'blocked')
		  AND COALESCE(archived_at, '') = ''
	`, now, workItemID)
	if err != nil {
		return err
	}
	if count, err := res.RowsAffected(); err != nil || count != 1 {
		return fmt.Errorf("work item %s cannot be reset (missing, archived, merge_pending, done, or cancelled)", workItemID)
	}

	for _, id := range ids {
		exp := nodes[id]
		res, err := tx.ExecContext(ctx, `
			UPDATE task_nodes
			SET status = 'pending', execution_token = '',
			    retry_count = CASE WHEN ? THEN 0 WHEN ? THEN retry_count+1 ELSE retry_count END,
			    updated_at = ?
			WHERE work_item_id = ? AND id = ? AND status = ? AND updated_at = ?
			  AND status IN ('done', 'blocked', 'skipped', 'pending', 'failed')
			  AND COALESCE(execution_token, '') = ''
		`, resetBudgets, exp.Charge, now, workItemID, id, string(exp.Status), exp.UpdatedAt)
		if err != nil {
			return err
		}
		if count, err := res.RowsAffected(); err != nil || count != 1 {
			return fmt.Errorf("reset CAS mismatch for node %s (expected status=%s)", id, exp.Status)
		}
	}
	return tx.Commit()
}

func detectRepeatedBlockedNodes(ctx context.Context, db *sql.DB, workItemID string, blockedSet map[string]bool) ([]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id FROM runs WHERE work_item_id = ? AND mode = 'team'
		ORDER BY created_at DESC LIMIT ?
	`, workItemID, unstableBlockedRunThreshold)
	if err != nil {
		return nil, err
	}
	var recentRunIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			recentRunIDs = append(recentRunIDs, id)
		}
	}
	_ = rows.Close()
	if len(recentRunIDs) < unstableBlockedRunThreshold {
		return nil, nil
	}

	blockCounts := make(map[string]int)
	for _, runID := range recentRunIDs {
		turns, err := loadRunTurns(ctx, db, runID)
		if err != nil {
			continue
		}
		seenInRun := make(map[string]bool)
		for _, t := range turns {
			if blockedSet[t.NodeID] && (t.Outcome == OutcomeBlocked || t.Outcome == OutcomeFailed || t.Outcome == OutcomeHumanGate) && !seenInRun[t.NodeID] {
				seenInRun[t.NodeID] = true
				blockCounts[t.NodeID]++
			}
		}
	}

	var repeated []string
	for id, cnt := range blockCounts {
		if cnt >= unstableBlockedRunThreshold {
			repeated = append(repeated, id)
		}
	}
	sort.Strings(repeated)
	return repeated, nil
}

func capturePreMutationSnapshot(workspaceRoot string) string {
	cmd := exec.Command("git", "stash", "create")
	cmd.Dir = workspaceRoot
	out, err := cmd.Output()
	if err == nil && strings.TrimSpace(string(out)) != "" {
		return "git-stash:" + strings.TrimSpace(string(out))
	}
	headCmd := exec.Command("git", "rev-parse", "--short", "HEAD")
	headCmd.Dir = workspaceRoot
	headOut, err := headCmd.Output()
	if err == nil && strings.TrimSpace(string(headOut)) != "" {
		return "git-head:" + strings.TrimSpace(string(headOut))
	}
	return ""
}

func stringField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func stringSliceField(m map[string]any, key string) []string {
	switch raw := m[key].(type) {
	case []string:
		var out []string
		for _, s := range raw {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	case []any:
		var out []string
		for _, item := range raw {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	default:
		return nil
	}
}

func mergeUniqueSlice(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	var out []string
	for _, list := range [][]string{a, b} {
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if _, dup := seen[item]; dup {
				continue
			}
			seen[item] = struct{}{}
			out = append(out, item)
		}
	}
	return out
}
