package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

type teamReplay struct {
	feedback    string
	worktree    *runner.WorktreeHandle
	failed      *workflow.NodeHandoff
	owners      map[string]bool
	refreshes   int
	refreshGate string
}

var diagnosticPath = regexp.MustCompile(`(?:^|[[:space:](])([^[:space:]():]+\.[[:alnum:]]+):[0-9]+`)

func remediationOwners(nodes []workflow.TaskNode, edges []workflow.TaskEdge, targetID string, h *workflow.NodeHandoff) (map[string]bool, error) {
	var files []string
	if v := h.ReviewVerdict; v != nil {
		files = workflow.RemediationFilePaths(v)
		if len(files) == 0 {
			return nil, fmt.Errorf("no hard findings to remediate")
		}
	} else {
		for _, match := range diagnosticPath.FindAllStringSubmatch(h.Summary, -1) {
			files = append(files, match[1])
		}
	}
	candidates := workflow.RemediationWriterCandidates(nodes, edges, targetID)
	owners := map[string]bool{}
	for _, file := range files {
		file = path.Clean(file)
		if file == "." || path.IsAbs(file) || file == ".." || strings.HasPrefix(file, "../") {
			return nil, fmt.Errorf("unowned finding %q", file)
		}
		found := false
		for _, n := range candidates {
			matches := matchesAnyPrefix(file, n.OwnedPathPrefixes)
			if len(n.OwnedPathPrefixes) == 0 {
				matches = len(candidates) == 1 || (n.Handoff != nil && slices.ContainsFunc(n.Handoff.FilesTouched, func(f string) bool { return path.Clean(f) == file }))
			}
			if matches {
				owners[n.ID] = true
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("unowned finding %q", file)
		}
	}
	// A command can fail without emitting source locations. Only a unique
	// upstream writer can safely receive an unattributed failure.
	if len(files) == 0 {
		for _, n := range candidates {
			if n.CanEditFiles {
				owners[n.ID] = true
			}
		}
		if len(owners) != 1 {
			return nil, fmt.Errorf("no unique upstream writer for failure")
		}
	}
	return owners, nil
}

func (r *teamReplay) assign(h *workflow.NodeHandoff, wt *runner.WorktreeHandle) {
	r.worktree = wt
	feedback := h.Summary
	if h.ReviewVerdict != nil {
		feedback = reviewFeedback(h.ReviewVerdict)
	}
	r.feedback = "\nRemediate these findings within your owned paths:\n" + feedback
}

// Drain active workers before reopening nodes so late completions cannot
// overwrite new attempts. Keep successful unrelated branches and their trees.
func reopenTeamNodes(ctx context.Context, db *sql.DB, detail *workflow.WorkItemDetail, completed map[string]TeamNodeRun, pending map[string]workflow.TaskNode, replay map[string]*teamReplay) error {
	reopen := map[string]bool{}
	charge := map[string]bool{}
	downstream := map[string]bool{}
	for id, n := range completed {
		if len(n.stale) > 0 {
			reopen[id] = true
			for _, a := range n.stale {
				reopen[a.ID] = true
			}
		}
		if len(n.owners) == 0 {
			continue
		}
		charge[id] = true
		for owner := range n.owners {
			reopen[owner] = true
			downstream[owner] = true
		}
	}
	expandDownstream(detail.Edges, downstream)
	for _, n := range detail.Nodes {
		if downstream[n.ID] && (n.NodeKind == workflow.NodeKindVerify || n.NodeKind == workflow.NodeKindReview || n.NodeKind == workflow.NodeKindMergeGate) {
			reopen[n.ID] = true
		}
	}
	for id := range reopen {
		if n, ok := completed[id]; ok && (n.protected || n.human) {
			return fmt.Errorf("automatic replay vetoed by protected node %s: %s", id, n.Reason)
		}
	}
	expected := make(map[string]nodeResetExpectation, len(reopen))
	for id := range reopen {
		if n, ok := completed[id]; ok {
			status := n.persistedStatus
			if status == "" {
				status = workflow.NodeStatus(n.Status)
			}
			expected[id] = nodeResetExpectation{Status: status, UpdatedAt: n.updatedAt, Charge: charge[id]}
		} else {
			expected[id] = nodeResetExpectation{Status: workflow.NodePending, UpdatedAt: pending[id].UpdatedAt, Charge: charge[id]}
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := resetTeamNodesAt(ctx, db, detail.ID, expected, false, now); err != nil {
		return err
	}
	for id, n := range completed {
		if len(n.stale) > 0 {
			replay[id].refreshes++
			for _, a := range n.stale {
				replay[a.ID].refreshGate = id
			}
			replay[id].owners = nil
		}
		if len(n.owners) == 0 {
			continue
		}
		replay[id].failed = n.Handoff
		replay[id].owners = maps.Clone(n.owners)
		for owner := range n.owners {
			replay[owner].assign(n.Handoff, completed[owner].Worktree)
		}
	}
	for _, n := range detail.Nodes {
		if reopen[n.ID] {
			if prev, ok := completed[n.ID]; ok && prev.Handoff != nil {
				n.Handoff = prev.Handoff
			}
			delete(completed, n.ID)
			n.UpdatedAt = now
			pending[n.ID] = n
		}
	}
	return nil
}

// Refresh against the same combined writer tree the gate will inspect.
func (r *teamReplay) projectionID(id string) string {
	if r != nil && r.refreshGate != "" {
		return r.refreshGate
	}
	return id
}

// A verifier on a fast branch must wait for the entire remediation batch.
func deferredVerifiers(pending map[string]workflow.TaskNode, replay map[string]*teamReplay, edges []workflow.TaskEdge) map[string]bool {
	wait := map[string]bool{}
	for id, n := range pending {
		if n.NodeKind == workflow.NodeKindReview && replay[id] != nil {
			maps.Copy(wait, replay[id].owners)
		}
	}
	if len(wait) > 0 {
		expandDownstream(edges, wait)
	}
	return wait
}

// shortCircuitUnchangedReviews checks whether any reopened review's remediation
// writer batch finished without changing the scoped tree (or reverted to a
// previously rejected tree). Halting before dispatching intermediate verify
// nodes avoids wasted verifier turns and prevents verifiers from mutating the tree.
func (s *TeamService) shortCircuitUnchangedReviews(
	ctx context.Context,
	db *sql.DB,
	claimMu *sync.Mutex,
	in TeamRunInput,
	runID string,
	detail *workflow.WorkItemDetail,
	scope reviewScope,
	depsByNode map[string][]string,
	completed map[string]TeamNodeRun,
	pending map[string]workflow.TaskNode,
	replay map[string]*teamReplay,
	iterCounter *int,
) (bool, error) {
	var reviewIDs []string
	for id, n := range pending {
		if n.NodeKind != workflow.NodeKindReview {
			continue
		}
		r := replay[id]
		if r == nil || r.failed == nil || len(r.owners) == 0 {
			continue
		}
		reviewIDs = append(reviewIDs, id)
	}
	if len(reviewIDs) == 0 {
		return false, nil
	}
	sort.Strings(reviewIDs)

	shortCircuited := false
	for _, revID := range reviewIDs {
		r := replay[revID]
		allOwnersDone := true
		for owner := range r.owners {
			res, ok := completed[owner]
			if !ok || res.Status != "done" {
				allOwnersDone = false
				break
			}
		}
		if !allOwnersDone {
			continue
		}

		revScope, _ := scope.ancestors(r.projectionID(revID), depsByNode, detail.Nodes, completed)
		if len(revScope.writers) > 0 {
			base, err := runner.ScopedTree(revScope.root, revScope.writers[0].InitialHead)
			if err != nil {
				return false, err
			}
			revScope.base = base
		}
		if revScope.base == "" {
			r.owners = nil
			continue
		}
		tree, err := revScope.current()
		if err != nil {
			return false, err
		}
		if tree == "" || tree == revScope.base || (!r.failed.HasRejectedTree(tree) && r.failed.TreeHash != tree) {
			r.owners = nil
			continue
		}

		// Preserve ready sibling passing reviews that can reuse their cached
		// passing verdict without invoking the model or intermediate verify nodes.
		var siblingIDs []string
		for sibID, sibNode := range pending {
			if sibID == revID || sibNode.NodeKind != workflow.NodeKindReview || sibNode.VerifySpec != nil {
				continue
			}
			if sr := replay[sibID]; sr != nil && sr.failed != nil {
				continue
			}
			if ancestorsReady(sibID, depsByNode, completed) {
				siblingIDs = append(siblingIDs, sibID)
			}
		}
		sort.Strings(siblingIDs)
		for _, sibID := range siblingIDs {
			sibScope, _ := scope.ancestors(replay[sibID].projectionID(sibID), depsByNode, detail.Nodes, completed)
			if len(sibScope.writers) > 0 {
				base, e := runner.ScopedTree(sibScope.root, sibScope.writers[0].InitialHead)
				if e != nil {
					continue
				}
				sibScope.base = base
			}
			sibTree, e := sibScope.current()
			if e != nil || sibTree == "" || sibTree == sibScope.base {
				continue
			}
			sibNode := pending[sibID]
			approved := sibNode.Handoff.ApprovedReviewFor(sibTree)
			if approved == nil {
				continue
			}
			claimMu.Lock()
			claimed, claimErr := s.Workflow.ClaimNode(ctx, in.WorkspaceRoot, in.WorkItemID, sibID)
			if claimErr != nil || claimed == nil {
				claimMu.Unlock()
				return false, fmt.Errorf("claim sibling review %s: %w", sibID, claimErr)
			}
			if dbApproved := claimed.Node.Handoff.ApprovedReviewFor(sibTree); dbApproved != nil {
				approved = dbApproved
			}
			reused := &workflow.NodeHandoff{
				TreeHash:      sibTree,
				ReviewVerdict: approved,
				Status:        "pass",
				Summary:       "Reused prior passing review for tree " + sibTree,
				EvidenceRefs:  []string{"git:" + sibTree},
			}
			adv, advErr := s.Workflow.SubmitNodeResult(ctx, workflow.SubmitNodeResultInput{
				DisableInPlaceRetry: true,
				WorkspaceRoot:       in.WorkspaceRoot,
				WorkItemID:          in.WorkItemID,
				NodeID:              sibID,
				ExecutionToken:      claimed.ExecutionToken,
				Status:              "pass",
				Summary:             reused.Summary,
				EvidenceRefs:        reused.EvidenceRefs,
				Handoff:             reused,
			})
			if advErr == nil {
				*iterCounter++
				nowStr := time.Now().UTC().Format(time.RFC3339Nano)
				turn := TurnRecord{
					ID:           newRunID("turn"),
					RunID:        runID,
					WorkItemID:   in.WorkItemID,
					NodeID:       sibID,
					Iteration:    *iterCounter,
					PhaseState:   "completed",
					Outcome:      OutcomeSuccess,
					FailureClass: DeriveFailureClass(OutcomeSuccess, ""),
					Material:     true,
					Handoff:      adv.Node.Handoff,
					StartedAt:    nowStr,
					FinishedAt:   nowStr,
				}
				_ = recordTurnStart(ctx, db, turn)
				_ = recordTurnFinish(ctx, db, turn)
				delete(pending, sibID)
				completed[sibID] = TeamNodeRun{
					persistedStatus: adv.Node.Status,
					NodeID:          sibNode.ID,
					NodeKind:        sibNode.NodeKind,
					Role:            sibNode.Role,
					Status:          "done",
					Reason:          reused.Summary,
					Handoff:         adv.Node.Handoff,
				}
			}
			claimMu.Unlock()
			if advErr != nil {
				return false, advErr
			}
		}

		rejected := *r.failed
		reason := "remediation reverted to previously rejected tree: " + rejected.Summary
		if rejected.TreeHash == tree {
			reason = "remediation left scoped tree unchanged: " + rejected.Summary
		}

		claimMu.Lock()
		adv, err := s.Workflow.ShortCircuitReviewNode(ctx, in.WorkspaceRoot, in.WorkItemID, revID, reason, &rejected)
		if err == nil {
			*iterCounter++
			nowStr := time.Now().UTC().Format(time.RFC3339Nano)
			turn := TurnRecord{
				ID:           newRunID("turn"),
				RunID:        runID,
				WorkItemID:   in.WorkItemID,
				NodeID:       revID,
				Iteration:    *iterCounter,
				PhaseState:   "completed",
				Outcome:      OutcomeHumanGate,
				FailureClass: FailureReviewChanges,
				Handoff:      adv.Node.Handoff,
				StartedAt:    nowStr,
				FinishedAt:   nowStr,
			}
			_ = recordTurnStart(ctx, db, turn)
			_ = recordTurnFinish(ctx, db, turn)
		}
		claimMu.Unlock()
		if err != nil {
			return false, err
		}

		revNode := pending[revID]
		delete(pending, revID)
		completed[revID] = TeamNodeRun{
			persistedStatus: adv.Node.Status,
			NodeID:          revNode.ID,
			NodeKind:        revNode.NodeKind,
			Role:            revNode.Role,
			Status:          "blocked",
			Reason:          reason,
			Handoff:         adv.Node.Handoff,
			human:           true,
		}
		r.owners = nil
		shortCircuited = true
	}
	return shortCircuited, nil
}
