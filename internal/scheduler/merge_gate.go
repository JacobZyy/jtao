package scheduler

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

// OwnershipViolation identifies a file modified outside a node's permitted scope.
type OwnershipViolation struct {
	NodeID            string   `json:"nodeId"`
	Role              string   `json:"role"`
	File              string   `json:"file"`
	CanEditFiles      bool     `json:"canEditFiles"`
	OwnedPathPrefixes []string `json:"ownedPathPrefixes,omitempty"`
}

// FileConflict identifies a file edited by multiple parallel upstream nodes.
type FileConflict struct {
	File    string   `json:"file"`
	NodeIDs []string `json:"nodeIds"`
}

// MergeGateResult is the deterministic verdict for joining parallel Team branches.
type MergeGateResult struct {
	OK                  bool                 `json:"ok"`
	Group               string               `json:"group"`
	BlockedNodeIDs      []string             `json:"blockedNodeIds,omitempty"`
	OwnershipViolations []OwnershipViolation `json:"ownershipViolations,omitempty"`
	Conflicts           []FileConflict       `json:"conflicts,omitempty"`
	TouchedFiles        []string             `json:"touchedFiles,omitempty"`
	MergedFindings      []string             `json:"mergedFindings,omitempty"`
	MergedNextSteps     []string             `json:"mergedNextSteps,omitempty"`
	Question            string               `json:"question,omitempty"`
	NextAction          string               `json:"nextAction,omitempty"`
}

// AssertEditableParallelOwnership requires disjoint scopes for unordered writers.
func AssertEditableParallelOwnership(detail workflow.WorkItemDetail) error {
	downstream := map[string]map[string]bool{}
	var writers []workflow.TaskNode
	for _, n := range detail.Nodes {
		if !n.CanEditFiles {
			continue
		}
		prefixes := make([]string, 0, len(n.OwnedPathPrefixes))
		for _, raw := range n.OwnedPathPrefixes {
			norm := filepath.ToSlash(filepath.Clean(normalizeRelPath(raw)))
			if !filepath.IsLocal(norm) || norm == "." || norm == "*" {
				return fmt.Errorf("editable node %q cannot declare wildcard ownedPathPrefix %q", n.ID, raw)
			}
			prefixes = append(prefixes, norm)
		}
		n.OwnedPathPrefixes = prefixes
		reachable := map[string]bool{n.ID: true}
		expandDownstream(detail.Edges, reachable)
		downstream[n.ID] = reachable
		for _, other := range writers {
			if reachable[other.ID] || downstream[other.ID][n.ID] {
				continue
			}
			if len(prefixes) == 0 || len(other.OwnedPathPrefixes) == 0 {
				return fmt.Errorf("parallel editable nodes %q and %q require non-empty ownedPathPrefixes", other.ID, n.ID)
			}
			for _, a := range prefixes {
				for _, b := range other.OwnedPathPrefixes {
					if strings.HasPrefix(a+"/", b+"/") || strings.HasPrefix(b+"/", a+"/") {
						return fmt.Errorf("parallel editable nodes %q and %q have overlapping ownedPathPrefixes %q and %q", other.ID, n.ID, b, a)
					}
				}
			}
		}
		writers = append(writers, n)
	}
	return nil
}

// EvaluateMergeGate deterministically checks upstream handoffs, file ownership boundaries,
// and parallel file conflicts before allowing parallel Team branches to merge.
func EvaluateMergeGate(group string, upstream []TeamNodeRun) MergeGateResult {
	res := MergeGateResult{Group: group}

	fileOwners := make(map[string][]string)
	touchedSet := make(map[string]struct{})
	findingSet := make(map[string]struct{})
	nextStepSet := make(map[string]struct{})

	for _, u := range upstream {
		st := strings.ToLower(strings.TrimSpace(u.Status))
		handoffSt := ""
		if u.Handoff != nil {
			handoffSt = strings.ToLower(strings.TrimSpace(u.Handoff.Status))
		}
		if st == "blocked" || st == "failed" || handoffSt == "blocked" || handoffSt == "needs-input" || handoffSt == "fail" {
			res.BlockedNodeIDs = append(res.BlockedNodeIDs, u.NodeID)
		}

		// Collect touched files from actual worktree diff + reported handoff.
		seenInNode := make(map[string]struct{})
		for _, raw := range u.FilesTouched {
			norm := normalizeRelPath(raw)
			if norm == "" {
				continue
			}
			if _, dup := seenInNode[norm]; dup {
				continue
			}
			seenInNode[norm] = struct{}{}
			touchedSet[norm] = struct{}{}
			fileOwners[norm] = append(fileOwners[norm], u.NodeID)

			if !u.CanEditFiles {
				res.OwnershipViolations = append(res.OwnershipViolations, OwnershipViolation{
					NodeID:       u.NodeID,
					Role:         u.Role,
					File:         norm,
					CanEditFiles: false,
				})
				continue
			}
			if len(u.OwnedPathPrefixes) > 0 && !matchesAnyPrefix(norm, u.OwnedPathPrefixes) {
				res.OwnershipViolations = append(res.OwnershipViolations, OwnershipViolation{
					NodeID:            u.NodeID,
					Role:              u.Role,
					File:              norm,
					CanEditFiles:      true,
					OwnedPathPrefixes: u.OwnedPathPrefixes,
				})
			}
		}

		if u.Handoff != nil {
			for _, f := range u.Handoff.Findings {
				f = strings.TrimSpace(f)
				if f == "" {
					continue
				}
				if _, ok := findingSet[f]; !ok {
					findingSet[f] = struct{}{}
					res.MergedFindings = append(res.MergedFindings, f)
				}
			}
			for _, ns := range u.Handoff.NextSteps {
				ns = strings.TrimSpace(ns)
				if ns == "" {
					continue
				}
				if _, ok := nextStepSet[ns]; !ok {
					nextStepSet[ns] = struct{}{}
					res.MergedNextSteps = append(res.MergedNextSteps, ns)
				}
			}
		}
	}

	for file, owners := range fileOwners {
		if len(owners) > 1 {
			sort.Strings(owners)
			res.Conflicts = append(res.Conflicts, FileConflict{File: file, NodeIDs: owners})
		}
	}
	sort.Slice(res.Conflicts, func(i, j int) bool { return res.Conflicts[i].File < res.Conflicts[j].File })

	for file := range touchedSet {
		res.TouchedFiles = append(res.TouchedFiles, file)
	}
	sort.Strings(res.TouchedFiles)

	res.OK = len(res.BlockedNodeIDs) == 0 && len(res.OwnershipViolations) == 0 && len(res.Conflicts) == 0
	if !res.OK {
		var parts []string
		if len(res.BlockedNodeIDs) > 0 {
			parts = append(parts, fmt.Sprintf("%d blocked upstream node(s): %s", len(res.BlockedNodeIDs), strings.Join(res.BlockedNodeIDs, ", ")))
		}
		if len(res.OwnershipViolations) > 0 {
			parts = append(parts, fmt.Sprintf("%d file ownership violation(s)", len(res.OwnershipViolations)))
		}
		if len(res.Conflicts) > 0 {
			parts = append(parts, fmt.Sprintf("%d parallel file conflict(s)", len(res.Conflicts)))
		}
		res.Question = "Resolve " + strings.Join(parts, "; ") + " before merging parallel results."
		if len(res.BlockedNodeIDs) > 0 {
			res.NextAction = "Fix blocked upstream node(s) and re-run `jtao team retry-blocked`."
		} else if len(res.OwnershipViolations) > 0 {
			res.NextAction = "Restrict edits to declared ownedPathPrefixes or reassign file ownership."
		} else {
			res.NextAction = "Assign a single owner per conflicted file before retrying the merge gate."
		}
	}
	return res
}

func normalizeRelPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = filepath.ToSlash(s)
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimLeft(s, "/")
	return s
}

func matchesAnyPrefix(file string, prefixes []string) bool {
	for _, raw := range prefixes {
		p := normalizeRelPath(raw)
		if p == "" {
			continue
		}
		if strings.HasSuffix(p, "/") {
			if strings.HasPrefix(file, p) {
				return true
			}
		} else if file == p || strings.HasPrefix(file, p+"/") {
			return true
		}
	}
	return false
}

type staleApprovals struct {
	nodes []workflow.TaskNode
	tree  string
	base  string
}

func (e *staleApprovals) Error() string {
	n := e.nodes[0]
	return fmt.Sprintf("stale %s approval for %s: expected tree %s", n.NodeKind, n.ID, e.tree)
}

// Check only approvals in the gate's dependency closure. A skipped review
// approves exactly the unchanged tree, never edits made after the skip.
func checkApprovals(nodes []workflow.TaskNode, tree string, edges []workflow.TaskEdge) error {
	// A later approval supersedes earlier ones of its kind along the same
	// dependency chain. Independent parallel approvals must all be current.
	parents := map[string][]string{}
	for _, e := range edges {
		parents[e.ToNodeID] = append(parents[e.ToNodeID], e.FromNodeID)
	}
	superseded := map[workflow.NodeKind]map[string]bool{workflow.NodeKindVerify: {}, workflow.NodeKindReview: {}}
	var mark func(string, map[string]bool)
	mark = func(id string, seen map[string]bool) {
		for _, p := range parents[id] {
			if !seen[p] {
				seen[p] = true
				mark(p, seen)
			}
		}
	}
	for _, n := range nodes {
		if seen := superseded[n.NodeKind]; seen != nil {
			mark(n.ID, seen)
		}
	}
	stale := &staleApprovals{tree: tree}
	for _, n := range nodes {
		if seen := superseded[n.NodeKind]; seen == nil || seen[n.ID] {
			continue
		}
		h := n.Handoff
		if (n.Status != workflow.NodeDone && n.Status != workflow.NodeSkipped) || tree == "" || h == nil || h.TreeHash == "" {
			return fmt.Errorf("missing %s approval for %s", n.NodeKind, n.ID)
		}
		if n.NodeKind == workflow.NodeKindReview && n.Status != workflow.NodeSkipped {
			if h.ReviewVerdict.Validate() != nil || h.ReviewVerdict.TreeHash != h.TreeHash || h.ReviewVerdict.Verdict != "pass" {
				return fmt.Errorf("review %s has no passing verdict", n.ID)
			}
		}
		if h.TreeHash != tree {
			stale.nodes = append(stale.nodes, n)
		}
	}
	if len(stale.nodes) > 0 {
		return stale
	}
	return nil
}

func (s *SoloService) checkSoloApprovals(ctx context.Context, root, id, cwd, ref string) error {
	detail, err := s.Workflow.GetWorkItem(ctx, root, id)
	if err != nil {
		return err
	}
	if detail == nil {
		return fmt.Errorf("work item %s missing", id)
	}
	for _, n := range detail.Nodes {
		if n.NodeKind == workflow.NodeKindReview || n.NodeKind == workflow.NodeKindVerify {
			tree, err := runner.ScopedTree(cwd, ref)
			if err != nil {
				return err
			}
			return checkApprovals(detail.Nodes, tree, detail.Edges)
		}
	}
	return nil
}

const maxApprovalRefreshCycles = 2

// Re-enter the normal Solo loop so reviews use the same sandbox, pacing,
// evidence and bounded writer remediation as their first execution.
type approvalRefresh struct {
	service *SoloService
	scope   *reviewScope
	cycles  int
}

func (a *approvalRefresh) retry(ctx context.Context, root, id string, gate *workflow.ClaimedCommand, err error) (bool, error) {
	stale, ok := err.(*staleApprovals)
	if !ok || a.cycles >= maxApprovalRefreshCycles {
		return false, err
	}
	current, e := a.scope.current()
	if e != nil {
		return false, e
	}
	if current != stale.tree {
		return false, fmt.Errorf("approval target differs from current worktree: %w", err)
	}
	if stale.base != "" {
		base, e := runner.ScopedTree(a.scope.root, stale.base)
		if e != nil {
			return false, e
		}
		a.scope.base = base
	}
	if e := a.service.Workflow.RequeueApprovals(ctx, root, id, gate, stale.nodes); e != nil {
		return false, e
	}
	a.cycles++
	return true, nil
}

// Hold a merge gate until all refreshed approvals are available, including
// indirect dependencies behind already completed tasks.
func ancestorsReady(id string, deps map[string][]string, completed map[string]TeamNodeRun) bool {
	seen := map[string]bool{}
	var ready func(string) bool
	ready = func(id string) bool {
		if seen[id] {
			return true
		}
		seen[id] = true
		for _, p := range deps[id] {
			if _, ok := completed[p]; !ok || !ready(p) {
				return false
			}
		}
		return true
	}
	return ready(id)
}

// A parallel verify must execute on the same projection reviewed by the
// gate. A local shared clone borrows Git objects without touching the
// workspace index, registering a worktree or creating a commit.
func checkoutVerificationTree(ctx context.Context, scope reviewScope, dir string) error {
	tree, err := scope.current()
	if err != nil {
		return err
	}
	for _, args := range [][]string{
		{"clone", "--quiet", "--shared", "--no-checkout", "--", scope.root, dir},
		{"-C", dir, "read-tree", "--reset", "-u", tree},
	} {
		if output, err := exec.CommandContext(ctx, "git", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("prepare combined verify tree: %w: %s", err, output)
		}
	}
	actual, err := runner.ScopedTree(dir, "")
	if err != nil {
		return err
	}
	if actual != tree {
		return fmt.Errorf("combined verify tree differs from requested tree %s", tree)
	}
	return nil
}
