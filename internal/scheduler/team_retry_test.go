package scheduler

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestTeamAdaptiveReplay(t *testing.T) {
	for _, tc := range []struct{ name, status, seq string }{
		{"business", "done", "EE"},
		{"review", "done", "EVREVR"},
		{"unchanged", "human-gate", "EVRE"},
		{"unowned", "human-gate", "EVR"},
		{"exhausted", "human-gate", "EVREVR"},
		{"manual", "human-gate", "E"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := initSoloGitRepo(t)
			ctx := t.Context()
			wf := workflow.NewService()
			defer wf.Close()
			verify := workflow.TaskNode{ID: "verify", Title: "Verify", NodeKind: workflow.NodeKindVerify, MaxRetries: 1}
			host := tc.name == "business" || tc.name == "manual"
			if host {
				verify.VerifySpec = &workflow.VerifyCommandSpec{Command: "sh", Args: []string{"-c", "grep -q fixed feature.go || { echo feature.go:1:wrong; exit 1; }"}}
				if tc.name == "manual" {
					verify.MaxRetries = 0
				}
			}
			nodes := []workflow.TaskNode{{ID: "edit", Title: "Edit", CanEditFiles: true, OwnedPathPrefixes: []string{"feature.go"}}, verify}
			if !host {
				nodes = append(nodes, workflow.TaskNode{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview, MaxRetries: 1})
			}
			nodes = append(nodes, workflow.TaskNode{ID: "gate", Title: "Gate", NodeKind: workflow.NodeKindMergeGate})
			var edges []workflow.TaskEdge
			for i := 1; i < len(nodes); i++ {
				edges = append(edges, workflow.TaskEdge{FromNodeID: nodes[i-1].ID, ToNodeID: nodes[i].ID})
			}
			_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: "repair", Title: "Repair", Objective: "repair", Nodes: nodes, Edges: edges})
			if err != nil {
				t.Fatal(err)
			}
			seq := ""
			ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
				switch {
				case strings.Contains(in.UserPrompt, "Node `edit`"):
					value := "bad"
					if seq != "" {
						if !strings.Contains(in.UserPrompt, "wrong") {
							t.Error("missing feedback")
						}
						if tc.name != "unchanged" {
							value = "fixed"
						}
					}
					seq += "E"
					writeSoloFile(t, in.ExecutionCwd, "feature.go", value)
				case strings.Contains(in.UserPrompt, "Node `verify`"):
					seq += "V"
				default:
					seq += "R"
					findings := []workflow.ReviewFinding{}
					if seq == "EVR" || tc.name == "exhausted" {
						file := "feature.go:1"
						if tc.name == "unowned" {
							file = "other.go:2"
						}
						findings = append(findings, workflow.ReviewFinding{Severity: "hard", Location: file, Evidence: "wrong", Fix: "correct"})
					}
					return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": findings, "spec": []any{}}}, nil
				}
				return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "ok"}}, nil
			}}
			svc := &TeamService{Workflow: wf}
			res, err := svc.Run(ctx, TeamRunInput{WorkspaceRoot: root, WorkItemID: "repair", RunnerOverride: ag, UseWorktree: tc.name == "business"})
			if err != nil || res.Run.Status != tc.status || seq != tc.seq {
				t.Fatalf("%s %s %s %v", seq, res.Run.Status, res.FinalNote, err)
			}
			if tc.name == "manual" {
				retry, e := svc.RetryBlocked(ctx, TeamRetryInput{WorkspaceRoot: root, RunID: res.Run.ID, RunnerOverride: ag})
				if e != nil || !retry.OK || seq != "EE" {
					t.Fatalf("%s %s %v", seq, retry.FinalNote, e)
				}
			}
		})
	}
}

func TestTeamApprovalRefreshLimit(t *testing.T) {
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()
	_, err := wf.CreateWorkItem(t.Context(), workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: "refresh", Title: "test", Objective: "test", Nodes: []workflow.TaskNode{
		{ID: "verify", Title: "verify", NodeKind: workflow.NodeKindVerify},
		{ID: "review", Title: "review", NodeKind: workflow.NodeKindReview},
		{ID: "gate", Title: "gate", NodeKind: workflow.NodeKindMergeGate},
	}, Edges: []workflow.TaskEdge{{FromNodeID: "verify", ToNodeID: "review"}, {FromNodeID: "review", ToNodeID: "gate"}}})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		writeSoloFile(t, root, "external", fmt.Sprint(calls))
		if strings.Contains(in.UserPrompt, "Frozen diff") {
			return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": []any{}}}, nil
		}
		return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "ok"}}, nil
	}}
	res, err := (&TeamService{Workflow: wf}).Run(t.Context(), TeamRunInput{WorkspaceRoot: root, WorkItemID: "refresh", RunnerOverride: ag})
	if err != nil || res.Run.Status != "human-gate" || calls != 2*(1+maxApprovalRefreshCycles) || !strings.Contains(res.FinalNote, "refresh limit") {
		t.Fatalf("%d %s %v", calls, res.FinalNote, err)
	}
}

func TestTeamParallelVerifyReopensOnlyOwner(t *testing.T) {
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()
	_, err := wf.CreateWorkItem(t.Context(), workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: "parallel", Title: "test", Objective: "test", Nodes: []workflow.TaskNode{
		{ID: "a", Title: "A", CanEditFiles: true, OwnedPathPrefixes: []string{"a.go"}},
		{ID: "b", Title: "B", CanEditFiles: true, OwnedPathPrefixes: []string{"b.go"}},
		{ID: "verify", Title: "verify", NodeKind: workflow.NodeKindVerify, MaxRetries: 1, VerifySpec: &workflow.VerifyCommandSpec{Command: "sh", Args: []string{"-c", "test -f b.go && grep -q fixed a.go || { echo a.go:1:wrong; exit 1; }"}}},
		{ID: "gate", Title: "gate", NodeKind: workflow.NodeKindMergeGate},
	}, Edges: []workflow.TaskEdge{{FromNodeID: "a", ToNodeID: "verify"}, {FromNodeID: "b", ToNodeID: "verify"}, {FromNodeID: "verify", ToNodeID: "gate"}}})
	if err != nil {
		t.Fatal(err)
	}
	a, b := 0, 0
	ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		if strings.Contains(in.UserPrompt, "Node `a`") {
			a++
			value := "bad"
			if a == 2 {
				value = "fixed"
			}
			writeSoloFile(t, in.ExecutionCwd, "a.go", value)
		} else {
			b++
			writeSoloFile(t, in.ExecutionCwd, "b.go", "ok")
		}
		return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "ok"}}, nil
	}}
	res, err := (&TeamService{Workflow: wf}).Run(t.Context(), TeamRunInput{WorkspaceRoot: root, WorkItemID: "parallel", RunnerOverride: ag})
	if err != nil || !res.OK || a != 2 || b != 1 {
		t.Fatalf("%d %d %s %v", a, b, res.FinalNote, err)
	}
}

func TestTeamVerifySealsPostTurnTree(t *testing.T) {
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()
	_, err := wf.CreateWorkItem(t.Context(), workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: "seal", Title: "test", Objective: "test", Nodes: []workflow.TaskNode{
		{ID: "verify", Title: "verify", NodeKind: workflow.NodeKindVerify},
		{ID: "gate", Title: "gate", NodeKind: workflow.NodeKindMergeGate},
	}, Edges: []workflow.TaskEdge{{FromNodeID: "verify", ToNodeID: "gate"}}})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		calls++
		writeSoloFile(t, root, "external", "changed")
		return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "ok"}}, nil
	}}
	res, err := (&TeamService{Workflow: wf}).Run(t.Context(), TeamRunInput{WorkspaceRoot: root, WorkItemID: "seal", RunnerOverride: ag})
	if err != nil || !res.OK || calls != 1 {
		t.Fatalf("%d %s %v", calls, res.FinalNote, err)
	}
}

func TestTeamProtectedFailureVetoesReplay(t *testing.T) {
	for _, tc := range []struct {
		name            string
		protectedNodeID string
	}{
		{name: "environment-error", protectedNodeID: "verify_env"},
		{name: "ownership-gate", protectedNodeID: "rogue_readonly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := initSoloGitRepo(t)
			ctx := t.Context()
			wf := workflow.NewService()
			defer wf.Close()

			nodes := []workflow.TaskNode{
				{ID: "edit", Title: "Edit", CanEditFiles: true, OwnedPathPrefixes: []string{"feature.go"}},
				{
					ID: "verify_biz", Title: "Business Verify", NodeKind: workflow.NodeKindVerify, MaxRetries: 1,
					VerifySpec: &workflow.VerifyCommandSpec{Command: "sh", Args: []string{"-c", "echo feature.go:1:wrong; exit 1"}},
				},
			}
			if tc.name == "environment-error" {
				nodes = append(nodes, workflow.TaskNode{
					ID: "verify_env", Title: "Env Verify", NodeKind: workflow.NodeKindVerify, MaxRetries: 1,
					VerifySpec: &workflow.VerifyCommandSpec{Command: "/nonexistent-jtao-env-binary-for-test"},
				})
			} else {
				nodes = append(nodes, workflow.TaskNode{
					ID: "rogue_readonly", Title: "Rogue ReadOnly", NodeKind: workflow.NodeKindTask, Role: "analyst", CanEditFiles: false,
				})
			}
			nodes = append(nodes, workflow.TaskNode{ID: "gate", Title: "Gate", NodeKind: workflow.NodeKindMergeGate})

			edges := []workflow.TaskEdge{
				{FromNodeID: "edit", ToNodeID: "verify_biz"},
				{FromNodeID: "edit", ToNodeID: tc.protectedNodeID},
				{FromNodeID: "verify_biz", ToNodeID: "gate"},
				{FromNodeID: tc.protectedNodeID, ToNodeID: "gate"},
			}
			if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
				WorkspaceRoot: root, ID: tc.name, Title: tc.name, Objective: "veto replay on protected failure",
				Nodes: nodes, Edges: edges,
			}); err != nil {
				t.Fatal(err)
			}

			var edits atomic.Int32
			ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
				if strings.Contains(in.UserPrompt, "Node `edit`") {
					edits.Add(1)
					writeSoloFile(t, in.ExecutionCwd, "feature.go", "bad")
					return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "edited", "filesTouched": []string{"feature.go"}}}, nil
				}
				// Read-only node triggers ownership-gate violation.
				return runner.RunTurnResult{ParsedJSON: map[string]any{
					"status":       "pass",
					"summary":      "accidentally edited",
					"filesTouched": []string{"feature.go"},
				}}, nil
			}}

			res, err := (&TeamService{Workflow: wf}).Run(ctx, TeamRunInput{
				WorkspaceRoot: root, WorkItemID: tc.name, Concurrency: 3, RunnerOverride: ag,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.OK || res.Run.Status != "blocked" {
				t.Fatalf("expected blocked run when protected sibling failed, got ok=%v status=%s note=%s", res.OK, res.Run.Status, res.FinalNote)
			}
			if edits.Load() != 1 {
				t.Fatalf("expected writer edit to run once (replay vetoed), got edits=%d", edits.Load())
			}

			detail, err := wf.GetWorkItem(ctx, root, tc.name)
			if err != nil {
				t.Fatal(err)
			}
			var protectedNode *workflow.TaskNode
			for i := range detail.Nodes {
				if detail.Nodes[i].ID == tc.protectedNodeID {
					protectedNode = &detail.Nodes[i]
					break
				}
			}
			if protectedNode == nil || protectedNode.Status != workflow.NodeBlocked || protectedNode.Handoff == nil {
				t.Fatalf("protected node state/evidence lost: %+v", protectedNode)
			}
			if tc.name == "environment-error" && len(protectedNode.EvidenceRefs) == 0 {
				t.Fatalf("expected environment error receipt evidence preserved, got %+v", protectedNode)
			}
		})
	}
}

func TestTeamReviewOscillationFailsClosed(t *testing.T) {
	root := initSoloGitRepo(t)
	ctx := t.Context()
	wf := workflow.NewService()
	defer wf.Close()
	_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: root, ID: "team-oscillate", Title: "Oscillate", Objective: "catch A->B->A in Team",
		Nodes: []workflow.TaskNode{
			{ID: "edit", Title: "Edit", CanEditFiles: true, OwnedPathPrefixes: []string{"feature.go"}},
			{ID: "verify", Title: "Verify", NodeKind: workflow.NodeKindVerify},
			{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview, MaxRetries: 2},
			{ID: "gate", Title: "Gate", NodeKind: workflow.NodeKindMergeGate},
		},
		Edges: []workflow.TaskEdge{
			{FromNodeID: "edit", ToNodeID: "verify"},
			{FromNodeID: "verify", ToNodeID: "review"},
			{FromNodeID: "review", ToNodeID: "gate"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	edits, reviews := 0, 0
	var reviewedTrees []string
	ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		switch {
		case strings.Contains(in.UserPrompt, "Node `edit`"):
			edits++
			value := "state-A"
			if edits == 2 {
				value = "state-B"
			}
			writeSoloFile(t, in.ExecutionCwd, "feature.go", value)
			return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "edited " + value}}, nil
		case strings.Contains(in.UserPrompt, "Node `verify`"):
			return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "verified"}}, nil
		default:
			reviews++
			tree, e := runner.ScopedTree(in.ExecutionCwd, "")
			if e != nil {
				t.Fatal(e)
			}
			reviewedTrees = append(reviewedTrees, tree)
			return runner.RunTurnResult{ParsedJSON: map[string]any{
				"verdict":   "changes-requested",
				"standards": []workflow.ReviewFinding{{Severity: "hard", Location: "feature.go:1", Evidence: "bad " + tree, Fix: "fix"}},
				"spec":      []any{},
			}}, nil
		}
	}}

	res, err := (&TeamService{Workflow: wf}).Run(ctx, TeamRunInput{
		WorkspaceRoot: root, WorkItemID: "team-oscillate", UseWorktree: true, RunnerOverride: ag,
	})
	if err != nil || res.Run.Status != "human-gate" {
		t.Fatalf("expected human-gate on Team A->B->A, got status=%s note=%s err=%v", res.Run.Status, res.FinalNote, err)
	}
	if edits != 3 || reviews != 2 || len(reviewedTrees) != 2 || reviewedTrees[0] == reviewedTrees[1] {
		t.Fatalf("expected 3 edits and 2 unique reviews, got edits=%d reviews=%d trees=%v", edits, reviews, reviewedTrees)
	}
	detail, err := wf.GetWorkItem(ctx, root, "team-oscillate")
	if err != nil {
		t.Fatal(err)
	}
	revHandoff := detail.Nodes[2].Handoff
	if revHandoff == nil || !revHandoff.HasRejectedTree(reviewedTrees[0]) || !revHandoff.HasRejectedTree(reviewedTrees[1]) {
		t.Fatalf("expected persisted rejected trees %v, got %+v", reviewedTrees, revHandoff)
	}
}

func TestTeamParallelSiblingReviewsReuseApprovalOnUnchangedReplay(t *testing.T) {
	root := initSoloGitRepo(t)
	ctx := t.Context()
	wf := workflow.NewService()
	defer wf.Close()
	_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: root, ID: "sibling-reviews", Title: "Sibling Reviews", Objective: "reuse passing sibling review on unchanged tree",
		Nodes: []workflow.TaskNode{
			{ID: "edit", Title: "Edit", CanEditFiles: true, OwnedPathPrefixes: []string{"feature.go"}},
			{ID: "review_pass", Title: "Pass Review", NodeKind: workflow.NodeKindReview, Acceptance: "CHECK_PASS", MaxRetries: 1},
			{ID: "review_fail", Title: "Fail Review", NodeKind: workflow.NodeKindReview, Acceptance: "CHECK_FAIL", MaxRetries: 1},
			{ID: "gate", Title: "Gate", NodeKind: workflow.NodeKindMergeGate},
		},
		Edges: []workflow.TaskEdge{
			{FromNodeID: "edit", ToNodeID: "review_pass"},
			{FromNodeID: "edit", ToNodeID: "review_fail"},
			{FromNodeID: "review_pass", ToNodeID: "gate"},
			{FromNodeID: "review_fail", ToNodeID: "gate"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var edits, passCalls, failCalls atomic.Int32
	ag := parallelTeamRunner{handler: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		switch {
		case strings.Contains(in.UserPrompt, "Node `edit`"):
			// Write initial content on attempt 1, leave tree unchanged on remediation attempt 2.
			if edits.Add(1) == 1 {
				writeSoloFile(t, in.ExecutionCwd, "feature.go", "initial")
			}
			return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "ok"}}, nil
		case strings.Contains(in.UserPrompt, "CHECK_PASS"):
			passCalls.Add(1)
			return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": []any{}}}, nil
		case strings.Contains(in.UserPrompt, "CHECK_FAIL"):
			failCalls.Add(1)
			return runner.RunTurnResult{ParsedJSON: map[string]any{
				"verdict":   "changes-requested",
				"standards": []workflow.ReviewFinding{{Severity: "hard", Location: "feature.go:1", Evidence: "needs fix", Fix: "fix it"}},
				"spec":      []any{},
			}}, nil
		default:
			t.Fatalf("unexpected prompt: %s", in.UserPrompt)
			return runner.RunTurnResult{}, nil
		}
	}}

	res, err := (&TeamService{Workflow: wf}).Run(ctx, TeamRunInput{
		WorkspaceRoot: root, WorkItemID: "sibling-reviews", Concurrency: 3, RunnerOverride: ag,
	})
	if err != nil || res.Run.Status != "human-gate" {
		t.Fatalf("expected human-gate, got status=%s note=%s err=%v", res.Run.Status, res.FinalNote, err)
	}
	if edits.Load() != 2 || passCalls.Load() != 1 || failCalls.Load() != 1 {
		t.Fatalf("expected edits=2 passCalls=1 failCalls=1 (no duplicate reviewer calls on unchanged tree), got edits=%d pass=%d fail=%d", edits.Load(), passCalls.Load(), failCalls.Load())
	}
	detail, err := wf.GetWorkItem(ctx, root, "sibling-reviews")
	if err != nil {
		t.Fatal(err)
	}
	if detail.Nodes[1].Status != workflow.NodeDone || detail.Nodes[1].Handoff == nil || detail.Nodes[1].Handoff.ReviewVerdict == nil || detail.Nodes[1].Handoff.ReviewVerdict.Verdict != "pass" {
		t.Fatalf("expected passing sibling review reused as done, got %+v", detail.Nodes[1])
	}
}

func TestResetTeamNodesCASRejectsCompetingClaimAndRollsBack(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()
	const id = "team-reset-cas"
	_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: root, ID: id, Title: "Reset CAS", Objective: "test transactional CAS rollback",
		Nodes: []workflow.TaskNode{
			{ID: "edit", Title: "Edit", CanEditFiles: true, Status: workflow.NodeDone},
			{ID: "verify", Title: "Verify", NodeKind: workflow.NodeKindVerify, Status: workflow.NodeBlocked, MaxRetries: 2},
			{ID: "gate", Title: "Gate", NodeKind: workflow.NodeKindMergeGate, Status: workflow.NodePending},
		},
		Edges: []workflow.TaskEdge{{FromNodeID: "edit", ToNodeID: "verify"}, {FromNodeID: "verify", ToNodeID: "gate"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	db, err := wf.DB(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	before, err := wf.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a competing worker claiming `gate` concurrently.
	if _, err := db.ExecContext(ctx, `UPDATE task_nodes SET status='active', execution_token='live-claim-tok' WHERE work_item_id=? AND id='gate'`, id); err != nil {
		t.Fatal(err)
	}

	err = resetTeamNodes(ctx, db, id, map[string]nodeResetExpectation{
		"edit":   {Status: workflow.NodeDone, UpdatedAt: before.Nodes[0].UpdatedAt},
		"verify": {Status: workflow.NodeBlocked, UpdatedAt: before.Nodes[1].UpdatedAt, Charge: true},
		"gate":   {Status: workflow.NodePending, UpdatedAt: before.Nodes[2].UpdatedAt},
	}, false)
	if err == nil {
		t.Fatal("expected CAS mismatch error on competing gate claim")
	}

	// Verify full rollback: edit still done, verify still blocked with retry_count=0, gate still holds competing token.
	after, err := wf.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Nodes[0].Status != workflow.NodeDone {
		t.Fatalf("edit partially reset despite rollback: %+v", after.Nodes[0])
	}
	if after.Nodes[1].Status != workflow.NodeBlocked || after.Nodes[1].RetryCount != 0 {
		t.Fatalf("verify partially reset despite rollback: %+v", after.Nodes[1])
	}
	if after.Nodes[2].Status != workflow.NodeActive || after.Nodes[2].ExecutionToken != "live-claim-tok" {
		t.Fatalf("competing gate claim overwritten: %+v", after.Nodes[2])
	}

	// The competing worker finishes and returns the gate to pending with a spent retry.
	if _, err := db.ExecContext(ctx, "UPDATE task_nodes SET status='pending', execution_token='', retry_count=1, updated_at='new-version' WHERE work_item_id=? AND id='gate'", id); err != nil {
		t.Fatal(err)
	}
	stale := map[string]nodeResetExpectation{"gate": {Status: workflow.NodePending, UpdatedAt: before.Nodes[2].UpdatedAt}}
	if err := resetNodesForRetry(ctx, db, id, stale); err == nil || !strings.Contains(err.Error(), "CAS mismatch") {
		t.Fatalf("expected stale pending reset to fail, got %v", err)
	}
	after, err = wf.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	if gate := after.Nodes[2]; gate.RetryCount != 1 || gate.UpdatedAt != "new-version" {
		t.Fatalf("stale reset overwrote retry budget: %+v", gate)
	}

	// Also verify cancelled work item cannot be reset.
	if _, err := wf.SetWorkItemStatus(ctx, root, id, workflow.WorkCancelled, true); err != nil {
		t.Fatal(err)
	}
	if err := resetTeamNodes(ctx, db, id, map[string]nodeResetExpectation{
		"edit": {Status: workflow.NodeDone, Token: ""},
	}, false); err == nil {
		t.Fatal("expected resetTeamNodes to refuse resetting cancelled work item")
	}
}

func TestResetTeamNodesRejectsPreExistingActiveClaimAndMergePending(t *testing.T) {
	ctx := t.Context()
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()

	// 1. Pre-existing active claim established BEFORE snapshot acquisition must be rejected by both resetTeamNodes and RetryBlocked.
	const activeID = "team-preexisting-active"
	_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: root, ID: activeID, Title: "Pre-existing Active", Objective: "reject live claim captured in snapshot",
		Nodes: []workflow.TaskNode{
			{ID: "edit", Title: "Edit", CanEditFiles: true, OwnedPathPrefixes: []string{"feature.go"}},
			{ID: "verify", Title: "Verify", NodeKind: workflow.NodeKindVerify, MaxRetries: 0, VerifySpec: &workflow.VerifyCommandSpec{Command: "sh", Args: []string{"-c", "echo feature.go:1:wrong; exit 1"}}},
		},
		Edges: []workflow.TaskEdge{{FromNodeID: "edit", ToNodeID: "verify"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := &TeamService{Workflow: wf}
	ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		writeSoloFile(t, in.ExecutionCwd, "feature.go", "bad")
		return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "ok"}}, nil
	}}
	first, err := svc.Run(ctx, TeamRunInput{WorkspaceRoot: root, WorkItemID: activeID, RunnerOverride: ag})
	if err != nil || first.Run.Status != "human-gate" {
		t.Fatalf("expected initial run human-gate, got status=%s note=%s err=%v", first.Run.Status, first.FinalNote, err)
	}

	db, err := wf.DB(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	// Competing worker claims `edit` BEFORE RetryBlocked reads its snapshot.
	if _, err := db.ExecContext(ctx, `UPDATE task_nodes SET status='active', execution_token='competing-live-claim' WHERE work_item_id=? AND id='edit'`, activeID); err != nil {
		t.Fatal(err)
	}

	// Direct resetTeamNodes must reject active/non-empty-token expectations even before starting a transaction.
	if err := resetTeamNodes(ctx, db, activeID, map[string]nodeResetExpectation{
		"edit":   {Status: workflow.NodeActive, Token: "competing-live-claim"},
		"verify": {Status: workflow.NodeBlocked},
	}, true); err == nil {
		t.Fatal("expected resetTeamNodes to reject active/non-empty-token expectation")
	}

	// RetryBlocked must also reject and leave the competing claim completely untouched.
	if _, err := svc.RetryBlocked(ctx, TeamRetryInput{WorkspaceRoot: root, RunID: first.Run.ID, RunnerOverride: ag}); err == nil {
		t.Fatal("expected RetryBlocked to reject pre-existing active upstream claim")
	}
	afterActive, err := wf.GetWorkItem(ctx, root, activeID)
	if err != nil {
		t.Fatal(err)
	}
	if afterActive.Nodes[0].Status != workflow.NodeActive || afterActive.Nodes[0].ExecutionToken != "competing-live-claim" {
		t.Fatalf("competing active claim on edit was cleared: %+v", afterActive.Nodes[0])
	}
	if afterActive.Nodes[1].Status != workflow.NodeBlocked {
		t.Fatalf("verify node mutated despite rollback: %+v", afterActive.Nodes[1])
	}

	// 2. WorkMergePending must be rejected by explicit allowlist in resetTeamNodes and RetryBlocked, rolling back cleanly.
	if _, err := db.ExecContext(ctx, `UPDATE task_nodes SET status='done', execution_token='' WHERE work_item_id=? AND id='edit'`, activeID); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, root, activeID, workflow.WorkMergePending, true); err != nil {
		t.Fatal(err)
	}
	if err := resetTeamNodes(ctx, db, activeID, map[string]nodeResetExpectation{
		"edit":   {Status: workflow.NodeDone},
		"verify": {Status: workflow.NodeBlocked},
	}, true); err == nil {
		t.Fatal("expected resetTeamNodes to reject WorkMergePending")
	}
	if _, err := svc.RetryBlocked(ctx, TeamRetryInput{WorkspaceRoot: root, RunID: first.Run.ID, RunnerOverride: ag}); err == nil {
		t.Fatal("expected RetryBlocked to reject WorkMergePending")
	}
	afterMergePending, err := wf.GetWorkItem(ctx, root, activeID)
	if err != nil {
		t.Fatal(err)
	}
	if afterMergePending.Status != workflow.WorkMergePending {
		t.Fatalf("WorkMergePending was overwritten: %s", afterMergePending.Status)
	}
	if afterMergePending.Nodes[0].Status != workflow.NodeDone || afterMergePending.Nodes[1].Status != workflow.NodeBlocked {
		t.Fatalf("nodes mutated despite WorkMergePending rejection: %+v", afterMergePending.Nodes)
	}
}

func TestTeamUnchangedTreeShortCircuitsBeforeMutatingVerifier(t *testing.T) {
	ctx := t.Context()
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()

	const id = "team-short-circuit-verify"
	_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: root, ID: id, Title: "Short-circuit verify", Objective: "halt before intermediate verify on unchanged remediation",
		Nodes: []workflow.TaskNode{
			{ID: "edit", Title: "Edit", CanEditFiles: true, OwnedPathPrefixes: []string{"feature.go"}},
			{ID: "verify", Title: "Verify", NodeKind: workflow.NodeKindVerify},
			{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview, MaxRetries: 2},
			{ID: "gate", Title: "Gate", NodeKind: workflow.NodeKindMergeGate},
		},
		Edges: []workflow.TaskEdge{
			{FromNodeID: "edit", ToNodeID: "verify"},
			{FromNodeID: "verify", ToNodeID: "review"},
			{FromNodeID: "review", ToNodeID: "gate"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	edits, verifies, reviews := 0, 0, 0
	ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		switch {
		case strings.Contains(in.UserPrompt, "Node `edit`"):
			edits++
			// Write on attempt 1, leave tree unchanged on attempt 2.
			if edits == 1 {
				writeSoloFile(t, in.ExecutionCwd, "feature.go", "v1")
			}
			return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "ok"}}, nil
		case strings.Contains(in.UserPrompt, "Node `verify`"):
			verifies++
			if verifies > 1 {
				// Would mutate the tree if wrongly dispatched before unchanged-tree check.
				writeSoloFile(t, in.ExecutionCwd, "verifier_mutated.txt", "mutated")
			}
			return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "verified"}}, nil
		default:
			reviews++
			return runner.RunTurnResult{ParsedJSON: map[string]any{
				"verdict":   "changes-requested",
				"standards": []workflow.ReviewFinding{{Severity: "hard", Location: "feature.go:1", Evidence: "needs fix", Fix: "fix it"}},
				"spec":      []any{},
			}}, nil
		}
	}}

	res, err := (&TeamService{Workflow: wf}).Run(ctx, TeamRunInput{WorkspaceRoot: root, WorkItemID: id, RunnerOverride: ag})
	if err != nil || res.Run.Status != "human-gate" {
		t.Fatalf("expected human-gate, got status=%s note=%s err=%v", res.Run.Status, res.FinalNote, err)
	}
	if edits != 2 || verifies != 1 || reviews != 1 {
		t.Fatalf("expected edits=2 verifies=1 reviews=1 (short-circuit before verify), got edits=%d verifies=%d reviews=%d", edits, verifies, reviews)
	}
	snap, err := InspectRun(ctx, wf, root, res.Run.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	last := snap.Turns[len(snap.Turns)-1]
	if last.Outcome != OutcomeHumanGate || last.FailureClass != FailureReviewChanges {
		t.Fatalf("expected human-gate/review-changes-requested turn, got %+v", last)
	}
}

func TestTeamProtectedGateBoundaryStopsRemediation(t *testing.T) {
	for _, kind := range []string{"review", "verify"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			root := initSoloGitRepo(t)
			wf := workflow.NewService()
			defer wf.Close()

			id := "team-gate-boundary-" + kind
			downstreamNode := workflow.TaskNode{ID: "downstream", Title: "Downstream", NodeKind: workflow.NodeKindReview, MaxRetries: 2}
			if kind == "verify" {
				downstreamNode = workflow.TaskNode{
					ID: "downstream", Title: "Downstream", NodeKind: workflow.NodeKindVerify, MaxRetries: 2,
					VerifySpec: &workflow.VerifyCommandSpec{Command: "sh", Args: []string{"-c", "echo feature.go:1:wrong; exit 1"}},
				}
			}
			_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
				WorkspaceRoot: root, ID: id, Title: id, Objective: "stop remediation at completed merge_gate",
				Nodes: []workflow.TaskNode{
					{ID: "edit", Title: "Edit", CanEditFiles: true, OwnedPathPrefixes: []string{"feature.go"}},
					{ID: "gate1", Title: "Gate 1", NodeKind: workflow.NodeKindMergeGate},
					downstreamNode,
					{ID: "gate2", Title: "Gate 2", NodeKind: workflow.NodeKindMergeGate},
				},
				Edges: []workflow.TaskEdge{
					{FromNodeID: "edit", ToNodeID: "gate1"},
					{FromNodeID: "gate1", ToNodeID: "downstream"},
					{FromNodeID: "downstream", ToNodeID: "gate2"},
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			edits := 0
			ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
				if strings.Contains(in.UserPrompt, "Node `edit`") {
					edits++
					writeSoloFile(t, in.ExecutionCwd, "feature.go", "bad")
					return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "edited", "filesTouched": []string{"feature.go"}}}, nil
				}
				return runner.RunTurnResult{ParsedJSON: map[string]any{
					"verdict":   "changes-requested",
					"standards": []workflow.ReviewFinding{{Severity: "hard", Location: "feature.go:1", Evidence: "wrong", Fix: "fix"}},
					"spec":      []any{},
				}}, nil
			}}

			svc := &TeamService{Workflow: wf}
			res, err := svc.Run(ctx, TeamRunInput{WorkspaceRoot: root, WorkItemID: id, RunnerOverride: ag})
			if err != nil || res.Run.Status != "human-gate" {
				t.Fatalf("expected human-gate at merge_gate boundary, got status=%s note=%s err=%v", res.Run.Status, res.FinalNote, err)
			}
			if edits != 1 {
				t.Fatalf("writer upstream of completed merge_gate must NOT be reopened: edits=%d", edits)
			}
			detail, err := wf.GetWorkItem(ctx, root, id)
			if err != nil {
				t.Fatal(err)
			}
			if detail.Nodes[0].Status != workflow.NodeDone || detail.Nodes[1].Status != workflow.NodeDone {
				t.Fatalf("edit and gate1 must stay done: %+v", detail.Nodes[:2])
			}

			// RetryBlocked must also refuse crossing gate1 to reopen edit.
			if _, err := svc.RetryBlocked(ctx, TeamRetryInput{WorkspaceRoot: root, RunID: res.Run.ID, RunnerOverride: ag}); err == nil {
				t.Fatal("expected RetryBlocked to refuse reopening writer across completed merge_gate")
			}
			if edits != 1 {
				t.Fatalf("RetryBlocked reopened writer across merge_gate: edits=%d", edits)
			}
		})
	}
}

func TestTeamApprovedReviewReuseABA(t *testing.T) {
	t.Run("refresh", func(t *testing.T) {
		ctx := t.Context()
		root := initSoloGitRepo(t)
		wf := workflow.NewService()
		defer wf.Close()

		const id = "team-aba-refresh"
		_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
			WorkspaceRoot: root, ID: id, Title: "Team ABA refresh", Objective: "reuse A across A->B->A approval refresh",
			Nodes: []workflow.TaskNode{
				{ID: "verify", Title: "Verify", NodeKind: workflow.NodeKindVerify},
				{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview},
				{ID: "gate", Title: "Gate", NodeKind: workflow.NodeKindMergeGate},
			},
			Edges: []workflow.TaskEdge{
				{FromNodeID: "verify", ToNodeID: "review"},
				{FromNodeID: "review", ToNodeID: "gate"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		verifyCalls, reviewCalls := 0, 0
		ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			if strings.Contains(in.UserPrompt, "Frozen diff") {
				reviewCalls++
				if reviewCalls == 1 {
					// After passing on A, mutate to B so gate triggers refresh #1.
					writeSoloFile(t, root, "feature.go", "state-B")
				} else if reviewCalls == 2 {
					// After passing on B, revert to A so gate triggers refresh #2; review on A must reuse cache.
					writeSoloFile(t, root, "feature.go", "state-A")
				}
				return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": []any{}}}, nil
			}
			verifyCalls++
			if verifyCalls == 1 {
				writeSoloFile(t, root, "feature.go", "state-A")
			}
			return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "verified"}}, nil
		}}

		res, err := (&TeamService{Workflow: wf}).Run(ctx, TeamRunInput{WorkspaceRoot: root, WorkItemID: id, RunnerOverride: ag})
		if err != nil || !res.OK || res.Run.Status != "done" {
			t.Fatalf("expected done, got ok=%v status=%s note=%s err=%v", res.OK, res.Run.Status, res.FinalNote, err)
		}
		if verifyCalls != 3 || reviewCalls != 2 {
			t.Fatalf("expected verifyCalls=3 and reviewCalls=2 (A reused with 0 new reviewer calls), got verify=%d review=%d", verifyCalls, reviewCalls)
		}
	})

	t.Run("retry-blocked", func(t *testing.T) {
		ctx := t.Context()
		root := initSoloGitRepo(t)
		wf := workflow.NewService()
		defer wf.Close()

		const id = "team-aba-retry"
		_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
			WorkspaceRoot: root, ID: id, Title: "Team ABA retry", Objective: "reuse A across A->B->C(reject)->RetryBlocked on A",
			Nodes: []workflow.TaskNode{
				{ID: "edit", Title: "Edit", CanEditFiles: true, OwnedPathPrefixes: []string{"feature.go"}},
				{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview, MaxRetries: 1, RetryCount: 1},
				{ID: "gate", Title: "Gate", NodeKind: workflow.NodeKindMergeGate},
			},
			Edges: []workflow.TaskEdge{
				{FromNodeID: "edit", ToNodeID: "review"},
				{FromNodeID: "review", ToNodeID: "gate"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		edits, reviewCalls := 0, 0
		ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			if strings.Contains(in.UserPrompt, "Node `edit`") {
				edits++
				if edits == 1 {
					writeSoloFile(t, in.ExecutionCwd, "feature.go", "state-A")
				} else {
					// On RetryBlocked, revert to previously approved state-A.
					writeSoloFile(t, in.ExecutionCwd, "feature.go", "state-A")
				}
				return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "edited"}}, nil
			}
			reviewCalls++
			switch reviewCalls {
			case 1:
				// Pass on A, then drift tree to B so gate refreshes review on B.
				writeSoloFile(t, root, "feature.go", "state-B")
				return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": []any{}}}, nil
			case 2:
				// Pass on B, then drift tree to C so gate refreshes review on C.
				writeSoloFile(t, root, "feature.go", "state-C")
				return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": []any{}}}, nil
			default:
				// Reject C with MaxRetries=0 -> human-gate while preserving ApprovedReviews[A] and [B].
				return runner.RunTurnResult{ParsedJSON: map[string]any{
					"verdict":   "changes-requested",
					"standards": []workflow.ReviewFinding{{Severity: "hard", Location: "feature.go:1", Evidence: "bad C", Fix: "revert to A"}},
					"spec":      []any{},
				}}, nil
			}
		}}

		svc := &TeamService{Workflow: wf}
		first, err := svc.Run(ctx, TeamRunInput{WorkspaceRoot: root, WorkItemID: id, RunnerOverride: ag})
		if err != nil || first.Run.Status != "human-gate" || reviewCalls != 3 {
			t.Fatalf("expected human-gate after A->B->C(reject), got status=%s calls=%d note=%s err=%v", first.Run.Status, reviewCalls, first.FinalNote, err)
		}

		// RetryBlocked re-runs edit (which reverts to A), then review must reuse ApprovedReviews[A] with 0 new reviewer calls.
		retry, err := svc.RetryBlocked(ctx, TeamRetryInput{WorkspaceRoot: root, RunID: first.Run.ID, RunnerOverride: ag})
		if err != nil || !retry.OK || retry.Run.Status != "done" || reviewCalls != 3 {
			t.Fatalf("expected RetryBlocked to reuse cached A approval with 0 new reviewer calls, got ok=%v status=%s calls=%d note=%s err=%v", retry.OK, retry.Run.Status, reviewCalls, retry.FinalNote, err)
		}
	})
}

func TestTeamRemediationOwnershipAndFeedback(t *testing.T) {
	a := workflow.TaskNode{ID: "a", NodeKind: workflow.NodeKindTask, CanEditFiles: true}
	b := workflow.TaskNode{ID: "b", NodeKind: workflow.NodeKindTask, CanEditFiles: true, Handoff: &workflow.NodeHandoff{FilesTouched: []string{"./b.go"}}}
	edges := []workflow.TaskEdge{{FromNodeID: "a", ToNodeID: "review"}, {FromNodeID: "b", ToNodeID: "review"}}
	h := &workflow.NodeHandoff{Summary: "b.go:1: failed"}
	check := func(want string, nodes ...workflow.TaskNode) {
		t.Helper()
		got, err := remediationOwners(nodes, edges, "review", h)
		if want == "" && (err == nil || len(got) != 0) || want != "" && (err != nil || len(got) != 1 || !got[want]) {
			t.Fatalf("want %q got %v %v", want, got, err)
		}
	}
	check("a", a)
	check("b", a, b)
	h.ReviewVerdict = &workflow.ReviewVerdict{
		Standards: []workflow.ReviewFinding{{Severity: "judgement", Location: "unowned.go:1"}},
		Spec:      []workflow.ReviewFinding{{Severity: "hard", Location: "b.go:2"}},
	}
	check("b", a, b)
	h.ReviewVerdict.Spec = nil
	h.ReviewVerdict.Standards[0].Location = "b.go:2"
	check("", a, b)
	check("", b)
	h.ReviewVerdict = nil
	b.OwnedPathPrefixes = []string{"src"}
	check("", b)
	check("", a, b)
	r := teamReplay{}
	r.assign(h, nil)
	r.assign(&workflow.NodeHandoff{Summary: "latest"}, nil)
	if strings.Contains(r.feedback, h.Summary) || !strings.Contains(r.feedback, "latest") {
		t.Fatal(r.feedback)
	}
}

func TestTeamStaggeredRemediationWaitsBeforeVerify(t *testing.T) {
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()
	const id = "stagger"
	_, err := wf.CreateWorkItem(t.Context(), workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: id, Title: id, Objective: id, Nodes: []workflow.TaskNode{
		{ID: "a", Title: "A", CanEditFiles: true, OwnedPathPrefixes: []string{"a.go"}},
		{ID: "verify", Title: "Verify A", NodeKind: workflow.NodeKindVerify},
		{ID: "b", Title: "B", CanEditFiles: true, OwnedPathPrefixes: []string{"b.go"}},
		{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview, MaxRetries: 2},
	}, Edges: []workflow.TaskEdge{{FromNodeID: "a", ToNodeID: "verify"}, {FromNodeID: "verify", ToNodeID: "review"}, {FromNodeID: "b", ToNodeID: "review"}}})
	if err != nil {
		t.Fatal(err)
	}
	var a, b, verifies, reviews int
	ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		switch {
		case strings.Contains(in.UserPrompt, "Node `a`"):
			a++
			writeSoloFile(t, in.ExecutionCwd, "a.go", "unchanged")
		case strings.Contains(in.UserPrompt, "Node `b`"):
			b++
			writeSoloFile(t, in.ExecutionCwd, "b.go", fmt.Sprint(b%2))
		case strings.Contains(in.UserPrompt, "Node `verify`"):
			verifies++
			if verifies > b && verifies > 1 {
				t.Errorf("verifier ran before B on round %d", verifies)
			}
		default:
			reviews++
			return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "changes-requested", "spec": []any{}, "standards": []workflow.ReviewFinding{
				{Severity: "hard", Location: "a.go:1", Evidence: "bad", Fix: "fix"},
				{Severity: "hard", Location: "b.go:1", Evidence: "bad", Fix: "fix"},
			}}}, nil
		}
		return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "ok"}}, nil
	}}
	res, err := (&TeamService{Workflow: wf}).Run(t.Context(), TeamRunInput{WorkspaceRoot: root, WorkItemID: id, RunnerOverride: ag, Concurrency: 1})
	if err != nil || res.Run.Status != "human-gate" || a != 3 || b != 3 || verifies != 2 || reviews != 2 {
		t.Fatalf("a=%d b=%d verify=%d review=%d: %s %v", a, b, verifies, reviews, res.FinalNote, err)
	}
}

func TestTeamRefreshUsesGateWriters(t *testing.T) {
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()
	const id = "combined"
	_, err := wf.CreateWorkItem(t.Context(), workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: id, Title: id, Objective: id, Nodes: []workflow.TaskNode{
		{ID: "a", Title: "A", CanEditFiles: true, OwnedPathPrefixes: []string{"a.go"}},
		{ID: "b", Title: "B", CanEditFiles: true, OwnedPathPrefixes: []string{"b.go"}},
		{ID: "verify", Title: "Verify", NodeKind: workflow.NodeKindVerify, VerifySpec: &workflow.VerifyCommandSpec{Command: "sh", Args: []string{"-c", "test -f a.go"}}},
		{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview},
		{ID: "gate", Title: "Gate", NodeKind: workflow.NodeKindMergeGate},
	}, Edges: []workflow.TaskEdge{{FromNodeID: "a", ToNodeID: "verify"}, {FromNodeID: "verify", ToNodeID: "review"}, {FromNodeID: "review", ToNodeID: "gate"}, {FromNodeID: "b", ToNodeID: "gate"}}})
	if err != nil {
		t.Fatal(err)
	}
	reviews := 0
	ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		if in.SandboxMode == "read-only" {
			reviews++
			if reviews == 2 && (!strings.Contains(in.UserPrompt, "a.go") || !strings.Contains(in.UserPrompt, "b.go")) {
				t.Errorf("incomplete combined diff: %s", in.UserPrompt)
			}
			return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": []any{}}}, nil
		}
		file := "a.go"
		if strings.Contains(in.UserPrompt, "Node `b`") {
			file = "b.go"
		}
		writeSoloFile(t, in.ExecutionCwd, file, "ok")
		return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "ok"}}, nil
	}}
	res, err := (&TeamService{Workflow: wf}).Run(t.Context(), TeamRunInput{WorkspaceRoot: root, WorkItemID: id, RunnerOverride: ag})
	if err != nil || !res.OK || reviews != 2 || res.NodeRuns[2].Handoff.TreeHash != res.NodeRuns[3].Handoff.TreeHash {
		t.Fatalf("reviews=%d: %s %v", reviews, res.FinalNote, err)
	}
}

func TestTeamShortCircuitErrorDrainsWorkers(t *testing.T) {
	ctx, root := t.Context(), initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()
	const id = "drain"
	_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: id, Title: id, Objective: id, Nodes: []workflow.TaskNode{
		{ID: "edit", Title: "Edit", CanEditFiles: true},
		{ID: "slow", Title: "Slow"},
		{ID: "verify", Title: "Verify", NodeKind: workflow.NodeKindVerify},
		{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview},
	}, Edges: []workflow.TaskEdge{{FromNodeID: "edit", ToNodeID: "verify"}, {FromNodeID: "verify", ToNodeID: "review"}}})
	if err != nil {
		t.Fatal(err)
	}
	db, err := wf.DB(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_block BEFORE UPDATE ON task_nodes WHEN NEW.id='review' AND NEW.status='blocked' BEGIN SELECT RAISE(ABORT,'forced failure'); END`); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	writeSoloFile(t, root, "edit.go", "bad")
	tree, err := runner.ScopedTree(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "edit.go")); err != nil {
		t.Fatal(err)
	}
	ag := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		switch {
		case strings.Contains(in.UserPrompt, "Node `edit`"):
			<-started
			writeSoloFile(t, in.ExecutionCwd, "edit.go", "bad")
		case strings.Contains(in.UserPrompt, "Node `slow`"):
			close(started)
			time.Sleep(500 * time.Millisecond)
		default:
			t.Error("unexpected dispatch")
		}
		return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "ok"}}, nil
	}}
	h := &workflow.NodeHandoff{TreeHash: tree}
	res, err := (&TeamService{Workflow: wf}).runWithSeeds(ctx, TeamRunInput{WorkspaceRoot: root, WorkItemID: id, RunnerOverride: ag, UseWorktree: true}, nil, map[string]*teamReplay{"review": {failed: h, owners: map[string]bool{"edit": true}}})
	if err == nil || !strings.Contains(err.Error(), "forced failure") || res.Run.Status != "blocked" || len(res.NodeRuns) != 2 || res.Run.TeamWorktrees["edit"] == nil || res.NodeRuns[1].Status != "done" {
		t.Fatalf("run=%+v err=%v", res, err)
	}
}
