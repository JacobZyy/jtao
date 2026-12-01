package workflow

import (
	"testing"
)

func TestEnsureIntegrationNodeReusesTerminalGateAndPreservesClaims(t *testing.T) {
	ctx := t.Context()
	ws := t.TempDir()
	svc := NewService()
	defer svc.Close()

	detail, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: ws,
		Title:         "Existing merge gate",
		Nodes: []TaskNode{
			{ID: "a"},
			{ID: "intermediate", NodeKind: NodeKindMergeGate},
			{ID: "b"},
			{ID: "c"},
			{ID: "final", NodeKind: NodeKindMergeGate, Role: "reviewer"},
		},
		Edges: []TaskEdge{
			{FromNodeID: "a", ToNodeID: "intermediate"},
			{FromNodeID: "intermediate", ToNodeID: "b"},
			{FromNodeID: "b", ToNodeID: "final"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := svc.ClaimNode(ctx, ws, detail.ID, "a")
	if err != nil || claimed == nil {
		t.Fatalf("claim before installing gate: %+v (%v)", claimed, err)
	}
	for range 2 {
		gate, err := svc.EnsureIntegrationNode(ctx, ws, detail.ID, false)
		if err != nil || gate != "final" {
			t.Fatalf("expected reuse of final gate, got %q (%v)", gate, err)
		}
	}
	in := SubmitNodeResultInput{
		WorkspaceRoot: ws, WorkItemID: detail.ID, NodeID: "a",
		ExecutionToken: claimed.ExecutionToken, EvidenceRefs: []string{"file:existing.txt"},
	}
	if _, err := svc.SkipIntegrationNode(ctx, in); err == nil {
		t.Fatal("host skip should only accept a merge gate")
	}
	if adv, err := svc.SubmitNodeResult(ctx, in); err != nil || adv.Node.Status != NodeDone || adv.Decision != DecisionContinue {
		t.Fatalf("original claim should remain usable: %+v (%v)", adv, err)
	}
	got, err := svc.GetWorkItem(ctx, ws, detail.ID)
	if err != nil || len(got.Nodes) != 5 || len(got.Edges) != 4 {
		t.Fatalf("expected a single added edge to the existing gate: %+v (%v)", got, err)
	}
	found := false
	for _, edge := range got.Edges {
		if edge == (TaskEdge{FromNodeID: "c", ToNodeID: "final"}) {
			found = true
		}
	}
	if !found || got.Nodes[4].Role != "reviewer" || got.Nodes[4].MaxRetries < 2 {
		t.Fatalf("unexpected terminal gate or dependencies: %+v", got)
	}
}
