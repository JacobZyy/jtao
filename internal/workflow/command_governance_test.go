package workflow

import (
	"strings"
	"sync"
	"testing"
)

// Stage an accepted repair without completing its source item. Deliberately
// submit without a handoff to ensure governance never depends on model text.
func stageOfflineRepair(t *testing.T, svc *SQLiteService, ws, id, tool string) SubmitNodeResultInput {
	t.Helper()
	ctx := t.Context()
	spec := VerifyCommandSpec{Command: tool, Args: []string{"--offline", "test"}}
	item, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: ws, Title: id, Nodes: []TaskNode{{ID: "build", VerifySpec: &spec}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimNode(ctx, ws, item.ID, "build")
	if err != nil || claim == nil {
		t.Fatalf("claim %s: %v", id, err)
	}
	before := ExecutionReceipt{
		WorkItemID: item.ID, NodeID: "build", RunID: "run-" + id, Cwd: ws, Command: tool,
		Args: spec.Args, ExitCode: 1, OutputExcerpt: "Cannot access central in offline mode",
	}
	failed, err := svc.RecordReceipt(ctx, ws, before)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	after.Args, after.ExitCode, after.OutputExcerpt = spec.Args[1:], 0, ""
	repaired, err := svc.RecordReceipt(ctx, ws, after)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyCommandRepair(ctx, ws, &claim.Node, failed.ID, repaired.ID, "audit"); err != nil {
		t.Fatal(err)
	}
	return SubmitNodeResultInput{
		WorkspaceRoot: ws, WorkItemID: item.ID, NodeID: "build",
		ExecutionToken: claim.ExecutionToken, ReceiptID: repaired.ID,
	}
}

func TestConcurrentCommandGovernanceAndCompletionReplay(t *testing.T) {
	ctx, ws := t.Context(), t.TempDir()
	a, b := NewService(), NewService()
	defer a.Close()
	defer b.Close()
	first := stageOfflineRepair(t, a, ws, "first", "mvn")
	second := stageOfflineRepair(t, b, ws, "second", "mvn")
	// Reopen from disk and race two independent SQLite writers.
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for svc, in := range map[*SQLiteService]SubmitNodeResultInput{a: first, b: second} {
		wg.Go(func() {
			if adv, err := svc.SubmitNodeResult(ctx, in); err != nil || adv.Decision != DecisionCompleted {
				t.Errorf("complete %s: %+v, %v", in.WorkItemID, adv, err)
			}
		})
	}
	wg.Wait()
	for _, in := range []SubmitNodeResultInput{first, second} {
		if _, err := a.SetWorkItemStatus(ctx, ws, in.WorkItemID, WorkDone, false); err != nil {
			t.Fatal(err)
		}
	}
	items, err := a.ListWorkItems(ctx, ws, []WorkItemStatus{WorkActive}, 10)
	if err != nil || len(items) != 1 || items[0].IsActive || strings.Count(items[0].Objective, "复发记录") != 1 ||
		!strings.Contains(items[0].Objective, first.ReceiptID) || !strings.Contains(items[0].Objective, second.ReceiptID) {
		t.Fatalf("expected one review item with two unique occurrences: %+v, %v", items, err)
	}
}

func TestCommandGovernanceScopeAndLifecycle(t *testing.T) {
	ctx, ws, other := t.Context(), t.TempDir(), t.TempDir()
	// A shared DB must still keep identical failures in two repos separate.
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	svc := NewService()
	defer svc.Close()
	if _, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{WorkspaceRoot: ws, Title: "selected", SetActive: true}); err != nil {
		t.Fatal(err)
	}
	complete := func(root, id, tool string) WorkItem {
		t.Helper()
		in := stageOfflineRepair(t, svc, root, id, tool)
		if _, err := svc.SubmitNodeResult(ctx, in); err != nil {
			t.Fatal(err)
		}
		items, err := svc.ListWorkItems(ctx, root, nil, 30)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range items {
			if item.OriginClient == CommandGovernanceOrigin && strings.Contains(item.Objective, in.ReceiptID) {
				return item
			}
		}
		t.Fatalf("no follow-up for %s", id)
		return WorkItem{}
	}
	setStatus := func(id string, status WorkItemStatus) {
		t.Helper()
		if _, err := svc.SetWorkItemStatus(ctx, ws, id, status, true); err != nil {
			t.Fatal(err)
		}
	}
	initial := complete(ws, "initial", "mvn")
	if complete(other, "other-repo", "mvn").ID == initial.ID || complete(ws, "other-cause", "cargo").ID == initial.ID {
		t.Fatal("merged different repositories or failure subjects")
	}
	for _, status := range []WorkItemStatus{WorkApproved, WorkExecuting, WorkBlocked, WorkMergePending} {
		setStatus(initial.ID, status)
		got := complete(ws, "repeat-"+string(status), "mvn")
		if got.ID != initial.ID || got.Status != status || got.IsActive {
			t.Fatalf("recurrence changed existing %s item: %+v", status, got)
		}
	}
	for _, status := range []WorkItemStatus{WorkDone, WorkCancelled} {
		setStatus(initial.ID, status)
		setStatus("initial", WorkDone)
		next := complete(ws, "after-"+string(status), "mvn")
		if next.ID == initial.ID || next.Status != WorkActive || strings.Contains(next.Objective, "复发记录") {
			t.Fatalf("expected fresh item after %s: %+v", status, next)
		}
		initial = next
	}
	active, err := svc.GetActiveWorkItem(ctx, ws)
	if err != nil || active == nil || active.ID != "selected" {
		t.Fatalf("changed the current work item: %+v, %v", active, err)
	}
}

func TestCommandGovernanceIgnoresUnverifiedFindings(t *testing.T) {
	ctx, ws := t.Context(), t.TempDir()
	svc := NewService()
	defer svc.Close()
	item, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: ws, Title: "ordinary", Nodes: []TaskNode{{ID: "check"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimNode(ctx, ws, item.ID, "check")
	if err != nil || claim == nil {
		t.Fatalf("claim: %v", err)
	}
	adv, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot: ws, WorkItemID: item.ID, NodeID: "check", ExecutionToken: claim.ExecutionToken,
		Handoff: &NodeHandoff{
			Status: "pass", EvidenceRefs: []string{"file:check.go"},
			Findings: []string{"[command-repair] check offline-dependency receipt:one -> receipt:two\n- mvn -o test\n+ mvn test"},
		},
	})
	if err != nil || adv.Decision != DecisionCompleted {
		t.Fatalf("ordinary node: %+v, %v", adv, err)
	}
	if items, err := svc.ListWorkItems(ctx, ws, nil, 10); err != nil || len(items) != 1 {
		t.Fatalf("untrusted finding created a follow-up: %+v, %v", items, err)
	}
}
