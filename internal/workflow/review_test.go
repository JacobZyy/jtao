package workflow

import (
	"slices"
	"testing"
)

func TestDualAxisVerdict(t *testing.T) {
	v := ReviewVerdict{TreeHash: "abc", Verdict: "pass", Standards: []ReviewFinding{}, Spec: nil}
	if v.Validate() == nil {
		t.Fatal("missing spec axis accepted")
	}
	v.Spec = []ReviewFinding{}
	v.Standards = []ReviewFinding{{Severity: "judgement", Location: "a:2", Evidence: "duplicate code", Fix: "extract"}}
	if err := v.Validate(); err != nil || v.Verdict != "pass" {
		t.Fatal("judgement forced veto", err)
	}
	v.Standards[0].Severity = "hard"
	if err := v.Validate(); err != nil || v.Verdict != "changes-requested" {
		t.Fatal("standards veto missing", err)
	}
	v.Standards[0].Severity = "unknown"
	if v.Validate() == nil {
		t.Fatal("unknown severity accepted")
	}
}

func TestReviewSpecAndLocations(t *testing.T) {
	v := ReviewVerdict{TreeHash: "abc", Standards: []ReviewFinding{}, SpecStatus: "missing", Verdict: "pass"}
	if err := v.Validate(); err != nil || v.Spec == nil {
		t.Fatalf("missing spec: %+v %v", v, err)
	}
	f := ReviewFinding{Location: ` ./src\file.go:03 `, Evidence: "failure", Severity: "hard", Fix: "repair"}
	v.Spec = []ReviewFinding{f}
	if v.Validate() == nil {
		t.Fatal("findings accepted without spec")
	}
	v.SpecStatus = "unknown"
	if v.Validate() == nil {
		t.Fatal("unknown status accepted")
	}
	v.SpecStatus = "available"
	if err := v.Validate(); err != nil || v.Spec[0].Location != "src/file.go:3" || v.Verdict != "changes-requested" {
		t.Fatal(v, err)
	}
	v.Spec = []ReviewFinding{f, f, f, f}
	if v.Validate() == nil {
		t.Fatal("unbounded findings")
	}
	for _, bad := range []string{"../a:1", "/a:1", "a:0", "a:-1", "a", "a:1:2", `C:\a:1`, "a/../../b:1"} {
		if NormalizeReviewLocation(bad) != "" {
			t.Errorf("accepted %q", bad)
		}
	}
	if NormalizeReviewLocation("general") != "general" {
		t.Fatal("general rejected")
	}
}

func TestBlueprintReviewAcceptance(t *testing.T) {
	nodes, _, err := NewService().expandBlueprint("feature", "deliver payments", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if n.NodeKind == NodeKindReview {
			if n.Acceptance != "deliver payments" {
				t.Fatal(n.Acceptance)
			}
			return
		}
	}
	t.Fatal("missing reviewer")
}

func TestResumeRejectedReviewReopensNearestWriters(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	svc := NewService()
	defer svc.Close()
	const id = "resume-review"
	_, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{WorkspaceRoot: root, ID: id, Title: "Review", Objective: "Review both edits",
		Nodes: []TaskNode{
			{ID: "prior", Title: "Prior", CanEditFiles: true, Status: NodeDone},
			{ID: "left", Title: "Left", CanEditFiles: true, Status: NodeDone},
			{ID: "right", Title: "Right", CanEditFiles: true, Status: NodeDone},
			{ID: "verify", Title: "Verify", NodeKind: NodeKindVerify, Status: NodeDone},
			{ID: "review", Title: "Review", NodeKind: NodeKindReview, MaxRetries: 2, RetryCount: 1},
		}, Edges: []TaskEdge{{"prior", "left"}, {"left", "verify"}, {"right", "verify"}, {"verify", "review"}}})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimNode(ctx, root, id, "review")
	if err != nil {
		t.Fatal(err)
	}
	v := &ReviewVerdict{TreeHash: "tree", Verdict: "changes-requested", Standards: []ReviewFinding{}, Spec: []ReviewFinding{{Severity: "hard", Location: "file:1", Evidence: "missing check", Fix: "validate input"}}}
	adv, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{WorkspaceRoot: root, WorkItemID: id, NodeID: "review", ExecutionToken: claim.ExecutionToken, Status: "blocked", Handoff: &NodeHandoff{TreeHash: "tree", ReviewVerdict: v}})
	if err != nil || adv.Decision != DecisionHumanGate {
		t.Fatalf("%+v %v", adv, err)
	}
	d, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	n := &d.Nodes[4]
	adv, err = svc.ResumeReview(ctx, root, d, n, "tree", false)
	if err != nil || adv.Decision != DecisionHumanGate || n.RetryCount != 1 {
		t.Fatalf("%+v %v", adv, err)
	}
	adv, err = svc.ResumeReview(ctx, root, d, n, "tree", true)
	if err != nil || adv.Decision != DecisionRetry || adv.Node.RetryCount != 2 {
		t.Fatalf("%+v %v", adv, err)
	}
	d, err = svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range d.Nodes {
		want := NodePending
		if node.ID == "prior" {
			want = NodeDone
		}
		if node.Status != want {
			t.Fatalf("%s status %s", node.ID, node.Status)
		}
	}
	for _, writer := range []string{"left", "right"} {
		claim, err = svc.ClaimNode(ctx, root, id, writer)
		if err != nil || claim == nil || claim.ReviewFeedback == nil || claim.ReviewFeedback.Spec[0] != v.Spec[0] {
			t.Fatalf("%+v %v", claim, err)
		}
	}
}

func TestReviewUpstreamTraversesNonEditableIntermediateNodes(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	svc := NewService()
	defer svc.Close()

	// 1. Traverses non-editable task/phase between writer and review and invalidates verify nodes along path.
	const id = "non-editable-intermediate"
	_, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: root, ID: id, Title: "Intermediate", Objective: "Traverse non-editable nodes",
		Nodes: []TaskNode{
			{ID: "writer", Title: "Writer", NodeKind: NodeKindTask, CanEditFiles: true, Status: NodeDone},
			{ID: "verify1", Title: "Verify 1", NodeKind: NodeKindVerify, Status: NodeDone},
			{ID: "summarize", Title: "Summarize", NodeKind: NodeKindPhase, CanEditFiles: false, Status: NodeDone},
			{ID: "verify2", Title: "Verify 2", NodeKind: NodeKindVerify, Status: NodeDone},
			{ID: "review", Title: "Review", NodeKind: NodeKindReview, MaxRetries: 2},
		},
		Edges: []TaskEdge{
			{FromNodeID: "writer", ToNodeID: "verify1"},
			{FromNodeID: "verify1", ToNodeID: "summarize"},
			{FromNodeID: "summarize", ToNodeID: "verify2"},
			{FromNodeID: "verify2", ToNodeID: "review"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimNode(ctx, root, id, "review")
	if err != nil {
		t.Fatal(err)
	}
	v := &ReviewVerdict{TreeHash: "tree1", Verdict: "changes-requested", Standards: []ReviewFinding{}, Spec: []ReviewFinding{{Severity: "hard", Location: "a.go:1", Evidence: "bug", Fix: "fix bug"}}}
	adv, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot: root, WorkItemID: id, NodeID: "review", ExecutionToken: claim.ExecutionToken,
		AllowReviewRemediation: true, Status: "blocked",
		Handoff: &NodeHandoff{TreeHash: "tree1", ReviewVerdict: v, Summary: "fix bug"},
	})
	if err != nil || adv.Decision != DecisionRetry {
		t.Fatalf("expected DecisionRetry across non-editable phase, got %+v err=%v", adv, err)
	}
	detail, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	wantStatus := map[string]NodeStatus{
		"writer":    NodePending,
		"verify1":   NodePending,
		"summarize": NodeDone,
		"verify2":   NodePending,
		"review":    NodePending,
	}
	for _, n := range detail.Nodes {
		if n.Status != wantStatus[n.ID] {
			t.Fatalf("node %s status=%s want=%s", n.ID, n.Status, wantStatus[n.ID])
		}
	}
	// Transitive readiness holds verify2 and review until writer and verify1 complete.
	ready, err := svc.ListReadyNodes(ctx, root, id)
	if err != nil || len(ready) != 1 || ready[0].ID != "writer" {
		t.Fatalf("expected only writer ready, got %+v err=%v", ready, err)
	}

	// 2. Respects protected merge_gate boundary (must not cross merge_gate to reopen earlier writer).
	const gatedID = "gated-intermediate"
	_, err = svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: root, ID: gatedID, Title: "Gated", Objective: "Stop at merge gate",
		Nodes: []TaskNode{
			{ID: "writer", Title: "Writer", NodeKind: NodeKindTask, CanEditFiles: true, Status: NodeDone},
			{ID: "gate", Title: "Gate", NodeKind: NodeKindMergeGate, Status: NodeDone},
			{ID: "summarize", Title: "Summarize", NodeKind: NodeKindTask, CanEditFiles: false, Status: NodeDone},
			{ID: "review", Title: "Review", NodeKind: NodeKindReview, MaxRetries: 2},
		},
		Edges: []TaskEdge{
			{FromNodeID: "writer", ToNodeID: "gate"},
			{FromNodeID: "gate", ToNodeID: "summarize"},
			{FromNodeID: "summarize", ToNodeID: "review"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err = svc.ClaimNode(ctx, root, gatedID, "review")
	if err != nil {
		t.Fatal(err)
	}
	adv, err = svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot: root, WorkItemID: gatedID, NodeID: "review", ExecutionToken: claim.ExecutionToken,
		AllowReviewRemediation: true, Status: "blocked",
		Handoff: &NodeHandoff{TreeHash: "tree1", ReviewVerdict: v, Summary: "fix bug"},
	})
	if err != nil || adv.Decision != DecisionHumanGate {
		t.Fatalf("expected DecisionHumanGate at merge_gate boundary, got %+v err=%v", adv, err)
	}
}

func TestCommitReviewReopenRejectsCompetingClaim(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	svc := NewService()
	defer svc.Close()

	const id = "cas-review-reopen"
	_, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: root, ID: id, Title: "CAS", Objective: "Guard review reopen with CAS",
		Nodes: []TaskNode{
			{ID: "edit", Title: "Edit", CanEditFiles: true, Status: NodeDone},
			{ID: "verify", Title: "Verify", NodeKind: NodeKindVerify, Status: NodeDone},
			{ID: "review", Title: "Review", NodeKind: NodeKindReview, MaxRetries: 2},
		},
		Edges: []TaskEdge{{FromNodeID: "edit", ToNodeID: "verify"}, {FromNodeID: "verify", ToNodeID: "review"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimNode(ctx, root, id, "review")
	if err != nil {
		t.Fatal(err)
	}
	v := &ReviewVerdict{TreeHash: "treeA", Verdict: "changes-requested", Standards: []ReviewFinding{}, Spec: []ReviewFinding{{Severity: "hard", Location: "a.go:1", Evidence: "bad", Fix: "fix"}}}
	adv, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot: root, WorkItemID: id, NodeID: "review", ExecutionToken: claim.ExecutionToken,
		Status: "blocked", Handoff: &NodeHandoff{TreeHash: "treeA", ReviewVerdict: v, Summary: "bad"},
	})
	if err != nil || adv.Decision != DecisionHumanGate {
		t.Fatalf("%+v %v", adv, err)
	}

	staleDetail, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	// A worker may also have finished a new attempt by the time we write.
	db, err := svc.DB(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	for _, index := range []int{1, 2} {
		snapshot, err := svc.GetWorkItem(ctx, root, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "UPDATE task_nodes SET updated_at='new-version' WHERE work_item_id=? AND id=?", id, snapshot.Nodes[index].ID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ResumeReview(ctx, root, snapshot, &snapshot.Nodes[2], "treeA", true); err == nil {
			t.Fatalf("accepted stale node %d", index)
		}
		after, err := svc.GetWorkItem(ctx, root, id)
		if err != nil || after.Nodes[0].Status != NodeDone || after.Nodes[1].Status != NodeDone || after.Nodes[2].Status != NodeBlocked {
			t.Fatalf("partial reopen: %+v %v", after, err)
		}
	}
	staleDetail, err = svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE task_nodes SET status='active', execution_token='competing-tok' WHERE work_item_id=? AND id='edit'`, id); err != nil {
		t.Fatal(err)
	}
	reviewNode := staleDetail.Nodes[2]
	if _, err := svc.ResumeReview(ctx, root, staleDetail, &reviewNode, "treeA", true); err == nil {
		t.Fatal("expected CAS mismatch error when upstream node was concurrently claimed")
	}

	// Verify entire transaction rolled back: verify stayed done, review stayed blocked, edit kept competing claim.
	after, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Nodes[0].Status != NodeActive || after.Nodes[0].ExecutionToken != "competing-tok" {
		t.Fatalf("competing claim was overwritten: %+v", after.Nodes[0])
	}
	if after.Nodes[1].Status != NodeDone {
		t.Fatalf("verify node was partially reset despite rollback: %+v", after.Nodes[1])
	}
	if after.Nodes[2].Status != NodeBlocked || after.Nodes[2].RetryCount != 0 {
		t.Fatalf("review node was mutated despite rollback: %+v", after.Nodes[2])
	}
}

func TestRecordIntegrationVerificationCompetingWrites(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	svc := NewService()
	defer svc.Close()

	const id = "cas-integration-verify"
	_, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: root, ID: id, Title: "Verify CAS", Objective: "Prevent stale receipt overwrite",
		Nodes: []TaskNode{
			{
				ID: "verify", Title: "Verify", NodeKind: NodeKindVerify, Status: NodeDone,
				Handoff:      &NodeHandoff{Status: "pass", TreeHash: "tree0", Summary: "ok", EvidenceRefs: []string{"receipt:r0"}},
				EvidenceRefs: []string{"receipt:r0"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	snap, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	staleNode := snap.Nodes[0]

	check1 := ReceiptVerifyResult{
		OK:      true,
		Receipt: &ExecutionReceipt{ID: "receipt:r1", WorkItemID: id, NodeID: "verify", TreeHash: "tree1"},
	}
	check2 := ReceiptVerifyResult{
		OK:      true,
		Receipt: &ExecutionReceipt{ID: "receipt:r2", WorkItemID: id, NodeID: "verify", TreeHash: "tree2"},
	}

	unversioned := staleNode
	unversioned.UpdatedAt = ""
	if err := svc.RecordIntegrationVerification(ctx, root, id, unversioned, check1); err == nil {
		t.Fatal("missing version bypassed receipt CAS")
	}

	// 1. First write from fresh snapshot succeeds.
	if err := svc.RecordIntegrationVerification(ctx, root, id, staleNode, check1); err != nil {
		t.Fatalf("first write failed: %v", err)
	}

	// 2. Competing write from the same stale snapshot MUST be rejected cleanly.
	if err := svc.RecordIntegrationVerification(ctx, root, id, staleNode, check2); err == nil {
		t.Fatal("expected competing write from stale snapshot to fail CAS")
	}

	// Verify first receipt and tree hash are completely intact.
	mid, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	if mid.Nodes[0].Handoff.TreeHash != "tree1" || !slices.Equal(mid.Nodes[0].EvidenceRefs, []string{"receipt:r0", "receipt:r1"}) {
		t.Fatalf("first write corrupted: handoff=%+v refs=%v", mid.Nodes[0].Handoff, mid.Nodes[0].EvidenceRefs)
	}

	// 3. Reloading fresh snapshot merges r2 cleanly while retaining r0 and r1.
	if err := svc.RecordIntegrationVerification(ctx, root, id, mid.Nodes[0], check2); err != nil {
		t.Fatalf("fresh write failed: %v", err)
	}
	final, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	wantRefs := []string{"receipt:r0", "receipt:r1", "receipt:r2"}
	if final.Nodes[0].Handoff.TreeHash != "tree2" || !slices.Equal(final.Nodes[0].EvidenceRefs, wantRefs) || !slices.Equal(final.Nodes[0].Handoff.EvidenceRefs, wantRefs) {
		t.Fatalf("merged write lost receipts: handoff=%+v refs=%v", final.Nodes[0].Handoff, final.Nodes[0].EvidenceRefs)
	}
}

func TestCommitReviewReopenRejectsPreExistingActiveClaim(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	svc := NewService()
	defer svc.Close()

	const id = "preexisting-claim"
	_, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: root, ID: id, Title: "Pre-existing claim", Objective: "Never clear active upstream claim captured in snapshot",
		Nodes: []TaskNode{
			{ID: "edit", Title: "Edit", CanEditFiles: true, Status: NodeDone},
			{ID: "verify", Title: "Verify", NodeKind: NodeKindVerify, Status: NodeDone},
			{ID: "review", Title: "Review", NodeKind: NodeKindReview, MaxRetries: 2},
		},
		Edges: []TaskEdge{{FromNodeID: "edit", ToNodeID: "verify"}, {FromNodeID: "verify", ToNodeID: "review"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimNode(ctx, root, id, "review")
	if err != nil {
		t.Fatal(err)
	}

	// Competing worker claims `edit` BEFORE SubmitNodeResult takes its snapshot.
	db, err := svc.DB(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE task_nodes SET status='active', execution_token='live-before-snapshot' WHERE work_item_id=? AND id='edit'`, id); err != nil {
		t.Fatal(err)
	}

	v := &ReviewVerdict{TreeHash: "treeA", Verdict: "changes-requested", Standards: []ReviewFinding{}, Spec: []ReviewFinding{{Severity: "hard", Location: "a.go:1", Evidence: "bad", Fix: "fix"}}}
	if _, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot: root, WorkItemID: id, NodeID: "review", ExecutionToken: claim.ExecutionToken,
		AllowReviewRemediation: true, Status: "blocked",
		Handoff: &NodeHandoff{TreeHash: "treeA", ReviewVerdict: v, Summary: "bad"},
	}); err == nil {
		t.Fatal("expected SubmitNodeResult to reject reopening pre-existing active upstream claim")
	}

	after, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Nodes[0].Status != NodeActive || after.Nodes[0].ExecutionToken != "live-before-snapshot" {
		t.Fatalf("pre-existing competing claim on edit was cleared: %+v", after.Nodes[0])
	}
	if after.Nodes[1].Status != NodeDone {
		t.Fatalf("verify should remain done: %+v", after.Nodes[1])
	}
	if after.Nodes[2].Status != NodeActive || after.Nodes[2].ExecutionToken != claim.ExecutionToken {
		t.Fatalf("review claim mutated despite rejection: %+v", after.Nodes[2])
	}

	// Block review without remediation, then verify ResumeReview also rejects the pre-existing active claim on edit.
	adv, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot: root, WorkItemID: id, NodeID: "review", ExecutionToken: claim.ExecutionToken,
		AllowReviewRemediation: false, Status: "blocked",
		Handoff: &NodeHandoff{TreeHash: "treeA", ReviewVerdict: v, Summary: "bad"},
	})
	if err != nil || adv.Decision != DecisionHumanGate {
		t.Fatalf("expected human-gate, got %+v err=%v", adv, err)
	}
	freshSnap, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	reviewNode := freshSnap.Nodes[2]
	if _, err := svc.ResumeReview(ctx, root, freshSnap, &reviewNode, "treeA", true); err == nil {
		t.Fatal("expected ResumeReview to reject pre-existing active upstream claim")
	}
	afterResume, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	if afterResume.Nodes[0].Status != NodeActive || afterResume.Nodes[0].ExecutionToken != "live-before-snapshot" {
		t.Fatalf("ResumeReview cleared pre-existing active claim: %+v", afterResume.Nodes[0])
	}
	if afterResume.Nodes[2].Status != NodeBlocked || afterResume.Nodes[2].RetryCount != 0 {
		t.Fatalf("review mutated despite ResumeReview rejection: %+v", afterResume.Nodes[2])
	}
}

func TestSoloScopedOwnershipFailsClosed(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	svc := NewService()
	defer svc.Close()

	// 1. Single scoped writer (`left.go`) with unmatched hard finding (`right.go:1`) must fail closed to human-gate.
	const singleID = "single-scoped-unmatched"
	_, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: root, ID: singleID, Title: "Single Scoped", Objective: "Fail closed on out-of-scope finding",
		Nodes: []TaskNode{
			{ID: "left", Title: "Left", CanEditFiles: true, OwnedPathPrefixes: []string{"left.go"}, Status: NodeDone},
			{ID: "verify", Title: "Verify", NodeKind: NodeKindVerify, Status: NodeDone},
			{ID: "review", Title: "Review", NodeKind: NodeKindReview, MaxRetries: 2},
		},
		Edges: []TaskEdge{{FromNodeID: "left", ToNodeID: "verify"}, {FromNodeID: "verify", ToNodeID: "review"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimNode(ctx, root, singleID, "review")
	if err != nil {
		t.Fatal(err)
	}
	unmatchedVerdict := &ReviewVerdict{
		TreeHash:  "tree1",
		Verdict:   "changes-requested",
		Standards: []ReviewFinding{},
		Spec:      []ReviewFinding{{Severity: "hard", Location: "right.go:1", Evidence: "bug in right", Fix: "fix right.go"}},
	}
	adv, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot: root, WorkItemID: singleID, NodeID: "review", ExecutionToken: claim.ExecutionToken,
		AllowReviewRemediation: true, Status: "blocked",
		Handoff: &NodeHandoff{TreeHash: "tree1", ReviewVerdict: unmatchedVerdict, Summary: "bug in right.go"},
	})
	if err != nil || adv.Decision != DecisionHumanGate {
		t.Fatalf("expected DecisionHumanGate for single scoped writer with unmatched finding, got %+v err=%v", adv, err)
	}
	detail, err := svc.GetWorkItem(ctx, root, singleID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Nodes[0].Status != NodeDone || detail.Nodes[1].Status != NodeDone {
		t.Fatalf("scoped writer or verify should not be reopened: %+v", detail.Nodes)
	}

	// ResumeReview must also stay human-gate when the only writer cannot own right.go.
	revNode := detail.Nodes[2]
	resumed, err := svc.ResumeReview(ctx, root, detail, &revNode, "tree1", true)
	if err != nil || resumed.Decision != DecisionHumanGate {
		t.Fatalf("expected ResumeReview human-gate, got %+v err=%v", resumed, err)
	}

	// filterVerdictForWriter must NEVER fall back to returning the full verdict for a scoped writer with no matching findings.
	if filtered := filterVerdictForWriter(unmatchedVerdict, detail.Nodes[0]); filtered != nil {
		t.Fatalf("expected nil filtered verdict for unmatched scoped writer, got %+v", filtered)
	}

	// 2. Scoped writer + unscoped fallback writer routes unmatched findings only to the unscoped writer.
	candidates := []TaskNode{
		{ID: "left", CanEditFiles: true, OwnedPathPrefixes: []string{"left.go"}},
		{ID: "general", CanEditFiles: true},
	}
	selected := selectRemediationWriters(candidates, unmatchedVerdict)
	if len(selected) != 1 || !selected["general"] || selected["left"] {
		t.Fatalf("expected only unscoped fallback writer selected, got %v", selected)
	}
	if filtered := filterVerdictForWriter(unmatchedVerdict, candidates[1]); filtered == nil || len(filtered.Spec) != 1 {
		t.Fatalf("expected unscoped writer to receive full verdict, got %+v", filtered)
	}

	// 3. Multiple scoped writers with an unmatched finding must fail closed (nil), not fail open to all writers.
	scopedOnly := []TaskNode{
		{ID: "left", CanEditFiles: true, OwnedPathPrefixes: []string{"left.go"}},
		{ID: "right", CanEditFiles: true, OwnedPathPrefixes: []string{"right.go"}},
	}
	mixedVerdict := &ReviewVerdict{
		TreeHash:  "tree2",
		Verdict:   "changes-requested",
		Standards: []ReviewFinding{{Severity: "hard", Location: "left.go:1", Evidence: "left issue", Fix: "fix left"}},
		Spec:      []ReviewFinding{{Severity: "hard", Location: "other.go:2", Evidence: "other issue", Fix: "fix other"}},
	}
	if sel := selectRemediationWriters(scopedOnly, mixedVerdict); len(sel) != 0 {
		t.Fatalf("expected fail-closed empty selection on unmatched finding across scoped writers, got %v", sel)
	}
}

func TestNodeHandoffRetainsApprovedReviewsAcrossABA(t *testing.T) {
	passA := &ReviewVerdict{TreeHash: "treeA", Verdict: "pass", Standards: []ReviewFinding{}, Spec: []ReviewFinding{}}
	passB := &ReviewVerdict{TreeHash: "treeB", Verdict: "pass", Standards: []ReviewFinding{}, Spec: []ReviewFinding{}}
	failC := &ReviewVerdict{TreeHash: "treeC", Verdict: "changes-requested", Standards: []ReviewFinding{}, Spec: []ReviewFinding{{Severity: "hard", Location: "a.go:1", Evidence: "bad", Fix: "fix"}}}

	h1 := &NodeHandoff{TreeHash: "treeA", ReviewVerdict: passA, Status: "pass"}
	preserveReviewHistory(nil, h1)
	if h1.ApprovedReviewFor("treeA") == nil {
		t.Fatal("expected treeA approved after first pass")
	}

	h2 := &NodeHandoff{TreeHash: "treeB", ReviewVerdict: passB, Status: "pass"}
	preserveReviewHistory(h1, h2)
	if h2.ApprovedReviewFor("treeA") == nil || h2.ApprovedReviewFor("treeB") == nil {
		t.Fatalf("expected both treeA and treeB retained across A->B, got %+v", h2.ApprovedReviews)
	}

	h3 := &NodeHandoff{TreeHash: "treeC", ReviewVerdict: failC, Status: "blocked"}
	preserveReviewHistory(h2, h3)
	if h3.ApprovedReviewFor("treeA") == nil || h3.ApprovedReviewFor("treeB") == nil {
		t.Fatalf("expected passing history retained across rejection on C, got %+v", h3.ApprovedReviews)
	}
	if !h3.HasRejectedTree("treeC") {
		t.Fatal("expected treeC in RejectedTreeHashes")
	}

	preserveReviewHistory(h3, h3)
	if h3.ApprovedTreeHash != "treeB" || h3.ApprovedVerdict == nil {
		t.Fatal("in-place resume lost the latest persisted approval")
	}

	// Backward compatibility: legacy handoff with only ApprovedTreeHash/ApprovedVerdict still resolves.
	legacy := &NodeHandoff{ApprovedTreeHash: "treeA", ApprovedVerdict: passA}
	if got := legacy.ApprovedReviewFor("treeA"); got == nil || got.Verdict != "pass" {
		t.Fatalf("expected legacy ApprovedTreeHash fallback to work, got %+v", got)
	}
}

func TestSubmitReviewFailStatusBlocksRemediation(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	svc := NewService()
	defer svc.Close()

	const id = "review-fail-blocks-remediation"
	_, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: root, ID: id, Title: "Fail status", Objective: "Fail status must not reopen writers",
		Nodes: []TaskNode{
			{ID: "edit", Title: "Edit", CanEditFiles: true, Status: NodeDone},
			{ID: "review", Title: "Review", NodeKind: NodeKindReview, MaxRetries: 2},
		},
		Edges: []TaskEdge{{FromNodeID: "edit", ToNodeID: "review"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimNode(ctx, root, id, "review")
	if err != nil {
		t.Fatal(err)
	}
	v := &ReviewVerdict{TreeHash: "tree1", Verdict: "changes-requested", Standards: []ReviewFinding{}, Spec: []ReviewFinding{{Severity: "hard", Location: "a.go:1", Evidence: "bad", Fix: "fix"}}}
	adv, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot: root, WorkItemID: id, NodeID: "review", ExecutionToken: claim.ExecutionToken,
		AllowReviewRemediation: true, Status: "fail", Summary: "reviewer crashed",
		Handoff: &NodeHandoff{TreeHash: "tree1", ReviewVerdict: v, Summary: "reviewer crashed"},
	})
	if err != nil || adv.Decision != DecisionBlocked {
		t.Fatalf("expected DecisionBlocked for review status=fail, got %+v err=%v", adv, err)
	}
	detail, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Nodes[0].Status != NodeDone {
		t.Fatalf("writer should remain done when review status=fail, got %+v", detail.Nodes[0])
	}
}

func TestReviewHistoryIgnoresInjectedApprovals(t *testing.T) {
	pass := func(tree string) *ReviewVerdict {
		return &ReviewVerdict{TreeHash: tree, Verdict: "pass", Standards: []ReviewFinding{}, Spec: []ReviewFinding{}}
	}
	for _, previous := range []*NodeHandoff{nil, {ApprovedReviews: map[string]*ReviewVerdict{"old": pass("old")}}} {
		h := &NodeHandoff{ApprovedReviews: map[string]*ReviewVerdict{"fake": pass("fake")}, ApprovedTreeHash: "fake", ApprovedVerdict: pass("fake")}
		if previous != nil {
			h.TreeHash, h.ReviewVerdict = "new", pass("new")
		}
		preserveReviewHistory(previous, h)
		if h.ApprovedReviewFor("fake") != nil || previous != nil && (h.ApprovedReviewFor("old") == nil || h.ApprovedReviewFor("new") == nil) {
			t.Fatalf("unexpected history: %+v", h)
		}
	}
}

func TestApprovalRefreshRejectsStaleVersionsAndIneligibleItems(t *testing.T) {
	ctx, root := t.Context(), t.TempDir()
	svc := NewService()
	defer svc.Close()
	const id = "refresh-cas"
	_, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{WorkspaceRoot: root, ID: id, Title: id, Objective: id, Nodes: []TaskNode{
		{ID: "verify", Title: "Verify", NodeKind: NodeKindVerify, Status: NodeDone, Handoff: &NodeHandoff{Status: "pass", TreeHash: "old"}},
		{ID: "review", Title: "Review", NodeKind: NodeKindReview, Status: NodeDone},
		{ID: "gate", Title: "Gate", NodeKind: NodeKindMergeGate},
	}})
	if err != nil {
		t.Fatal(err)
	}
	gate, err := svc.ClaimNode(ctx, root, id, "gate")
	if err != nil || gate == nil {
		t.Fatalf("claim: %v", err)
	}
	d, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	db, err := svc.DB(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	check := ReceiptVerifyResult{OK: true, Receipt: &ExecutionReceipt{ID: "receipt:new", WorkItemID: id, NodeID: "verify", TreeHash: "new"}}
	for _, tc := range []struct {
		status   WorkItemStatus
		archived string
	}{
		{WorkMergePending, ""}, {WorkDone, ""}, {WorkCancelled, ""}, {WorkExecuting, "archived"},
	} {
		if _, err := db.ExecContext(ctx, "UPDATE work_items SET status=?, archived_at=? WHERE id=?", tc.status, tc.archived, id); err != nil {
			t.Fatal(err)
		}
		if err := svc.RecordIntegrationVerification(ctx, root, id, d.Nodes[0], check); err == nil {
			t.Fatalf("accepted %+v", tc)
		}
	}
	if _, err := db.ExecContext(ctx, "UPDATE work_items SET status='blocked', archived_at='' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE task_nodes SET updated_at='new-version' WHERE work_item_id=? AND id='review'", id); err != nil {
		t.Fatal(err)
	}
	if err := svc.RequeueApprovals(ctx, root, id, gate, d.Nodes[:2]); err == nil {
		t.Fatal("stale settled review was reopened")
	}
	after, err := svc.GetWorkItem(ctx, root, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != WorkBlocked || after.Nodes[2].ExecutionToken != gate.ExecutionToken || after.Nodes[0].Status != NodeDone || after.Nodes[0].Handoff.TreeHash != "old" {
		t.Fatalf("partial refresh: %+v", after)
	}
	if err := svc.RequeueApprovals(ctx, root, id, gate, after.Nodes[:2]); err != nil {
		t.Fatal(err)
	}
}

func TestResumeReviewWithoutRejection(t *testing.T) {
	for name, verdict := range map[string]*ReviewVerdict{"interrupted": nil, "invalid": {TreeHash: "tree", Verdict: "unknown"}} {
		t.Run(name, func(t *testing.T) {
			ctx, root := t.Context(), t.TempDir()
			svc := NewService()
			defer svc.Close()
			const id = "resume-interrupted"
			_, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{WorkspaceRoot: root, ID: id, Title: "Review", Objective: "Resume review",
				Nodes: []TaskNode{{ID: "review", Title: "Review", NodeKind: NodeKindReview, MaxRetries: 2, RetryCount: 1}}})
			if err != nil {
				t.Fatal(err)
			}
			claim, err := svc.ClaimNode(ctx, root, id, "review")
			if err != nil {
				t.Fatal(err)
			}
			_, err = svc.SubmitNodeResult(ctx, SubmitNodeResultInput{WorkspaceRoot: root, WorkItemID: id, NodeID: "review", ExecutionToken: claim.ExecutionToken, Status: "fail", Handoff: &NodeHandoff{TreeHash: "tree", ReviewVerdict: verdict}})
			if err != nil {
				t.Fatal(err)
			}
			d, err := svc.GetWorkItem(ctx, root, id)
			if err != nil {
				t.Fatal(err)
			}
			adv, err := svc.ResumeReview(ctx, root, d, &d.Nodes[0], "tree", false)
			if err != nil || adv.Decision != DecisionContinue || adv.Node.Status != NodePending || adv.Node.RetryCount != 1 {
				t.Fatalf("expected requeue without spending a retry, got %+v err=%v", adv, err)
			}
			if _, err := svc.ClaimNode(ctx, root, id, "review"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
