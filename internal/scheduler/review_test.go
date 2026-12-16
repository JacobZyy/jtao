package scheduler

import (
	"context"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestReviewSchedulers(t *testing.T) {
	for _, mode := range []string{"solo", "team"} {
		for _, scenario := range []string{"skip", "pass", "hard"} {
			t.Run(mode+"/"+scenario, func(t *testing.T) {
				ctx := context.Background()
				root := initSoloGitRepo(t)
				writeSoloFile(t, root, "prior", "unrelated")
				wf := workflow.NewService()
				defer wf.Close()
				_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: "review-work", Title: "Review", Objective: "deliver feature", Nodes: []workflow.TaskNode{
					{ID: "edit", Title: "Edit", CanEditFiles: true, OwnedPathPrefixes: []string{"feature"}},
					{ID: "inspect", Title: "Inspect", NodeKind: workflow.NodeKindReview, Acceptance: "feature works"},
				}, Edges: []workflow.TaskEdge{{FromNodeID: "edit", ToNodeID: "inspect"}}})
				if err != nil {
					t.Fatal(err)
				}
				calls := 0
				fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
					calls++
					if calls == 1 {
						if strings.Contains(in.UserPrompt, "Fowler") {
							t.Error("rubric in coding turn")
						}
						if scenario != "skip" {
							writeSoloFile(t, in.ExecutionCwd, "feature", "added")
						}
						if mode == "team" {
							return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "edited"}}, nil
						}
						return soloSuccess("edited", "file:feature")
					}
					if in.SandboxMode != "read-only" || in.SessionID != "" || strings.Contains(in.UserPrompt, "unrelated") {
						t.Error("review isolation")
					}
					for _, want := range []string{"Fowler", "deliver feature", "feature works", "+added"} {
						if !strings.Contains(in.UserPrompt, want) {
							t.Errorf("missing %s", want)
						}
					}
					findings := []workflow.ReviewFinding{}
					if scenario == "hard" {
						findings = append(findings, workflow.ReviewFinding{Location: "feature:1", Evidence: "bad", Severity: "hard", Fix: "repair"})
					}
					return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": findings}}, nil
				}}
				if mode == "solo" {
					res, e := (&SoloService{Workflow: wf}).Run(ctx, SoloRunInput{WorkspaceRoot: root, WorkItemID: "review-work", IsolationMode: workflow.IsolationDirect, RunnerOverride: fake, MaxIterations: 3})
					if e != nil || ((res.Run.Status == "done") != (scenario != "hard")) {
						t.Fatalf("%s %s %v", res.Run.Status, res.FinalNote, e)
					}
				} else {
					res, e := (&TeamService{Workflow: wf}).Run(ctx, TeamRunInput{WorkspaceRoot: root, WorkItemID: "review-work", RunnerOverride: fake, UseWorktree: true})
					if e != nil || res.OK != (scenario != "hard") {
						t.Fatalf("%s %s %v", res.Run.Status, res.FinalNote, e)
					}
				}
				d, e := wf.GetWorkItem(ctx, root, "review-work")
				if e != nil {
					t.Fatal(e)
				}
				n := d.Nodes[1]
				if n.NodeKind != workflow.NodeKindReview || n.Handoff == nil || n.Handoff.TreeHash == "" {
					t.Fatalf("missing review %+v", n)
				}
				if scenario == "skip" {
					if calls != 1 || n.Status != workflow.NodeSkipped {
						t.Fatalf("calls %d status %s", calls, n.Status)
					}
				} else {
					v := n.Handoff.ReviewVerdict
					if calls != 2 || v == nil || v.TreeHash != n.Handoff.TreeHash || (v.Verdict == "changes-requested") != (scenario == "hard") {
						t.Fatalf("verdict %+v handoff %+v", v, n.Handoff)
					}
				}
				if checkApprovals(d.Nodes, "changed", d.Edges) == nil {
					t.Fatal("stale review accepted")
				}
				if (checkApprovals(d.Nodes, n.Handoff.TreeHash, d.Edges) == nil) != (scenario != "hard") {
					t.Fatal("incorrect approval")
				}
			})
		}
	}
}

func TestVerifyReceiptRejectsChangedTree(t *testing.T) {
	ctx := context.Background()
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()
	_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: "verify-tree", Title: "verify", Objective: "verify", Nodes: []workflow.TaskNode{
		{ID: "check", Title: "Verify", NodeKind: workflow.NodeKindVerify, VerifySpec: &workflow.VerifyCommandSpec{Command: "git", Args: []string{"status", "--short"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: root, WorkItemID: "verify-tree", IsolationMode: workflow.IsolationDirect, RunnerOverride: stubAgentRunner{fn: func(context.Context, runner.RunTurnInput) (runner.RunTurnResult, error) {
		t.Fatal("unexpected model call")
		return runner.RunTurnResult{}, nil
	}}})
	if err != nil || res.Run.Status != "done" {
		t.Fatalf("%v %s", err, res.FinalNote)
	}
	d, err := wf.GetWorkItem(ctx, root, "verify-tree")
	if err != nil {
		t.Fatal(err)
	}
	n := d.Nodes[0]
	receipt, err := wf.GetReceipt(ctx, root, n.EvidenceRefs[0])
	if err != nil || receipt == nil || receipt.TreeHash == "" || receipt.TreeHash != n.Handoff.TreeHash {
		t.Fatalf("missing binding %+v %v", receipt, err)
	}
	if err := svc.checkSoloApprovals(ctx, root, d.ID, root, "HEAD"); err != nil {
		t.Fatal(err)
	}
	writeSoloFile(t, root, "late", "changed")
	if err := svc.checkSoloApprovals(ctx, root, d.ID, root, ""); err == nil {
		t.Fatal("stale verification accepted")
	}
}

func TestTeamGateRejectsEditAfterReview(t *testing.T) {
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()
	ctx := context.Background()
	_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: root, ID: "stale", Title: "stale", Objective: "reject stale approval",
		Nodes: []workflow.TaskNode{
			{ID: "review", Title: "Review unchanged", NodeKind: workflow.NodeKindReview},
			{ID: "edit", Title: "Change later", CanEditFiles: true, OwnedPathPrefixes: []string{"late"}},
			{ID: "gate", Title: "Gate", NodeKind: workflow.NodeKindMergeGate},
		},
		Edges: []workflow.TaskEdge{{FromNodeID: "review", ToNodeID: "edit"}, {FromNodeID: "edit", ToNodeID: "gate"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		writeSoloFile(t, in.ExecutionCwd, "late", "change")
		return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "changed"}}, nil
	}}
	res, err := (&TeamService{Workflow: wf}).Run(ctx, TeamRunInput{WorkspaceRoot: root, WorkItemID: "stale", RunnerOverride: fake})
	if err != nil || res.OK || !strings.Contains(res.Run.SummaryText, "stale review") {
		t.Fatalf("gate: %s %v", res.Run.SummaryText, err)
	}
}

func TestLatestApprovalsRespectParallelBranches(t *testing.T) {
	nodes := []workflow.TaskNode{
		{ID: "first", NodeKind: workflow.NodeKindVerify, Status: workflow.NodeDone, Handoff: &workflow.NodeHandoff{TreeHash: "old"}},
		{ID: "second", NodeKind: workflow.NodeKindVerify, Status: workflow.NodeDone, Handoff: &workflow.NodeHandoff{TreeHash: "new"}},
	}
	if checkApprovals(nodes, "new", nil) == nil {
		t.Fatal("independent stale branch accepted")
	}
	edges := []workflow.TaskEdge{{FromNodeID: "first", ToNodeID: "second"}}
	if err := checkApprovals(nodes, "new", edges); err != nil {
		t.Fatal(err)
	}
	if checkApprovals(nodes, "old", edges) == nil {
		t.Fatal("superseded verification accepted")
	}
}
