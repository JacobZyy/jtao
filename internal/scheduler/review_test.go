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
					if scenario == "hard" && calls == 3 {
						if in.SandboxMode == "read-only" || !strings.Contains(in.UserPrompt, "repair") {
							t.Error("expected editable remediation")
						}
						if mode == "team" {
							return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "unchanged"}}, nil
						}
						return soloSuccess("unchanged")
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
					wantCalls := 2
					if scenario == "hard" {
						wantCalls++
					}
					if calls != wantCalls || v == nil || v.TreeHash != n.Handoff.TreeHash || (v.Verdict == "changes-requested") != (scenario == "hard") {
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

func TestTeamGateRefreshesAfterEdit(t *testing.T) {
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
		if in.SandboxMode == "read-only" {
			return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": []any{}}}, nil
		}
		writeSoloFile(t, in.ExecutionCwd, "late", "change")
		return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "changed"}}, nil
	}}
	res, err := (&TeamService{Workflow: wf}).Run(ctx, TeamRunInput{WorkspaceRoot: root, WorkItemID: "stale", RunnerOverride: fake})
	if err != nil || !res.OK || res.NodeRuns[0].Handoff.ReviewVerdict == nil {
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

func TestSoloReviewRemediation(t *testing.T) {
	for _, tc := range []struct {
		name, sequence, status string
		retries                int
	}{
		{"fixed", "EVREVR", "done", 1},
		{"unchanged", "EVRE", "human-gate", 1},
		{"exhausted", "EVREVREVR", "human-gate", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root := initSoloGitRepo(t)
			wf := workflow.NewService()
			defer wf.Close()
			const id = "remediate"
			_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: id, Title: "Review", Objective: "fix feature", Nodes: []workflow.TaskNode{
				{ID: "edit", Title: "Edit", CanEditFiles: true},
				{ID: "verify", Title: "Verify", NodeKind: workflow.NodeKindVerify},
				{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview},
			}, Edges: []workflow.TaskEdge{{FromNodeID: "edit", ToNodeID: "verify"}, {FromNodeID: "verify", ToNodeID: "review"}}})
			if err != nil {
				t.Fatal(err)
			}
			seq := ""
			seen := map[string]bool{}
			external := false
			fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
				switch {
				case strings.Contains(in.UserPrompt, "Node `edit`"):
					if seq != "" {
						for _, want := range []string{"feature:1", "wrong value", "use correct value"} {
							if !strings.Contains(in.UserPrompt, want) {
								t.Fatalf("missing %q in %s", want, in.UserPrompt)
							}
						}
					}
					seq += "E"
					if seq == "E" || tc.name != "unchanged" {
						writeSoloFile(t, root, "feature", seq)
					}
					return soloSuccess("edited", "file:feature")
				case strings.Contains(in.UserPrompt, "Node `verify`"):
					seq += "V"
					return soloSuccess("verified", "file:feature")
				default:
					seq += "R"
					tree, e := runner.ScopedTree(root, "")
					if e != nil || seen[tree] || in.SandboxMode != "read-only" {
						t.Fatalf("invalid review at %s %v", seq, e)
					}
					seen[tree] = true
					findings := []workflow.ReviewFinding{}
					if !external && (tc.name != "fixed" || seq == "EVR") {
						findings = append(findings, workflow.ReviewFinding{Severity: "hard", Location: "feature:1", Evidence: "wrong value", Fix: "use correct value"})
					}
					return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": findings, "spec": []any{}}}, nil
				}
			}}
			svc := &SoloService{Workflow: wf}
			res, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: root, WorkItemID: id, IsolationMode: workflow.IsolationDirect, RunnerOverride: fake, MaxIterations: 15})
			if err != nil || seq != tc.sequence || res.Run.Status != tc.status {
				t.Fatalf("%s %s %s %v", seq, res.Run.Status, res.FinalNote, err)
			}
			snap, err := InspectRun(ctx, wf, root, res.Run.ID, id)
			if err != nil {
				t.Fatal(err)
			}
			review := snap.WorkItem.Nodes[2]
			if review.RetryCount != tc.retries || snap.Turns[2].FailureClass != "review-changes-requested" {
				t.Fatalf("%+v %+v", review, snap.Turns[2])
			}
			if tc.status == "human-gate" {
				last := snap.Turns[len(snap.Turns)-1]
				if last.Outcome != OutcomeHumanGate || last.FailureClass != "review-changes-requested" || !strings.Contains(res.FinalNote, "wrong value") {
					t.Fatalf("%+v %s", last, res.FinalNote)
				}
			}
			if tc.name == "exhausted" {
				resume := func() SoloRunResult {
					r, e := svc.Resume(ctx, root, res.Run.ID, 20, 0, PacingConfig{}, fake)
					if e != nil {
						t.Fatal(e)
					}
					return r
				}
				if r := resume(); r.Run.Status != "human-gate" || seq != tc.sequence {
					t.Fatalf("unchanged resume %s %+v", seq, r)
				}
				external = true
				writeSoloFile(t, root, "feature", "manual correction")
				if r := resume(); r.Run.Status != "done" || seq != tc.sequence+"VR" {
					t.Fatalf("changed resume %s %+v", seq, r)
				}
			}
		})
	}
}

func TestSoloVerifyFailureClass(t *testing.T) {
	ctx := context.Background()
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()
	_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: "business", Title: "Verify", Objective: "verify", Nodes: []workflow.TaskNode{
		{ID: "task", Title: "Task", MaxRetries: 1, VerifySpec: &workflow.VerifyCommandSpec{Command: "sh", Args: []string{"-c", "exit 1"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := (&SoloService{Workflow: wf}).Run(ctx, SoloRunInput{WorkspaceRoot: root, WorkItemID: "business", IsolationMode: workflow.IsolationDirect, RunnerOverride: stubAgentRunner{fn: func(context.Context, runner.RunTurnInput) (runner.RunTurnResult, error) { return soloSuccess("done") }}})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := InspectRun(ctx, wf, root, res.Run.ID, "business")
	if err != nil || len(snap.Turns) != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	for _, turn := range snap.Turns {
		if turn.FailureClass != "verify-failed" {
			t.Fatalf("%+v", turn)
		}
	}
}

func TestSoloReviewOscillationFailsClosed(t *testing.T) {
	ctx := context.Background()
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()
	const id = "solo-oscillate"
	_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: root, ID: id, Title: "Oscillate", Objective: "prevent A->B->A review loop",
		Nodes: []workflow.TaskNode{
			{ID: "edit", Title: "Edit", CanEditFiles: true},
			{ID: "verify", Title: "Verify", NodeKind: workflow.NodeKindVerify},
			{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview, MaxRetries: 2},
		},
		Edges: []workflow.TaskEdge{{FromNodeID: "edit", ToNodeID: "verify"}, {FromNodeID: "verify", ToNodeID: "review"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	edits, reviews, verifies := 0, 0, 0
	var reviewedTrees []string
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		switch {
		case strings.Contains(in.UserPrompt, "Node `edit`"):
			edits++
			// A -> B -> A oscillation across remediation attempts.
			content := "state-A"
			if edits == 2 {
				content = "state-B"
			}
			writeSoloFile(t, root, "feature.go", content)
			return soloSuccess("edited "+content, "file:feature.go")
		case strings.Contains(in.UserPrompt, "Node `verify`"):
			verifies++
			return soloSuccess("verified", "file:feature.go")
		default:
			reviews++
			tree, e := runner.ScopedTree(root, "")
			if e != nil {
				t.Fatal(e)
			}
			reviewedTrees = append(reviewedTrees, tree)
			return runner.RunTurnResult{ParsedJSON: map[string]any{
				"verdict":   "changes-requested",
				"standards": []workflow.ReviewFinding{{Severity: "hard", Location: "feature.go:1", Evidence: "rejected " + tree, Fix: "fix properly"}},
				"spec":      []any{},
			}}, nil
		}
	}}

	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: root, WorkItemID: id, IsolationMode: workflow.IsolationDirect, RunnerOverride: fake, MaxIterations: 15})
	if err != nil || res.Run.Status != "human-gate" {
		t.Fatalf("expected human-gate on A->B->A, got status=%s note=%s err=%v", res.Run.Status, res.FinalNote, err)
	}
	if verifies != 2 {
		t.Fatalf("expected no verification on rejected A, got %d verifications", verifies)
	}
	if edits != 3 || reviews != 2 || len(reviewedTrees) != 2 || reviewedTrees[0] == reviewedTrees[1] {
		t.Fatalf("expected 3 edits and 2 unique reviews (never re-reviewing A), got edits=%d reviews=%d trees=%v", edits, reviews, reviewedTrees)
	}
	snap, err := InspectRun(ctx, wf, root, res.Run.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	last := snap.Turns[len(snap.Turns)-1]
	if last.Outcome != OutcomeHumanGate || last.FailureClass != FailureReviewChanges {
		t.Fatalf("expected last turn human-gate/review-changes-requested, got %+v", last)
	}
	revHandoff := snap.WorkItem.Nodes[2].Handoff
	if revHandoff == nil || !revHandoff.HasRejectedTree(reviewedTrees[0]) || !revHandoff.HasRejectedTree(reviewedTrees[1]) {
		t.Fatalf("expected persisted rejected trees %v, got %+v", reviewedTrees, revHandoff)
	}

	// Resuming on already-rejected tree A must immediately fail closed without invoking reviewer.
	resumed, err := svc.Resume(ctx, root, res.Run.ID, 20, 0, PacingConfig{}, fake)
	if err != nil || resumed.Run.Status != "human-gate" || reviews != 2 {
		t.Fatalf("expected resume on rejected A to fail closed with 0 new reviews, got status=%s reviews=%d err=%v", resumed.Run.Status, reviews, err)
	}
}

func TestSoloMultiWriterRemediationBatch(t *testing.T) {
	for _, tc := range []struct {
		name           string
		owned          bool
		rightEdits     bool
		staggered      bool
		wantStatus     string
		wantLeftCalls  int
		wantRightCalls int
		wantVerify     int
		wantReviews    int
	}{
		{name: "second-writer-edits", owned: false, rightEdits: true, wantStatus: "done", wantLeftCalls: 2, wantRightCalls: 2, wantVerify: 2, wantReviews: 2},
		{name: "both-noop-halts-before-verify", owned: false, rightEdits: false, wantStatus: "human-gate", wantLeftCalls: 2, wantRightCalls: 2, wantVerify: 1, wantReviews: 1},
		{name: "staggered-noop", staggered: true, wantStatus: "human-gate", wantLeftCalls: 2, wantRightCalls: 2, wantVerify: 1, wantReviews: 1},
		{name: "owned-routing-skips-left", owned: true, rightEdits: true, wantStatus: "done", wantLeftCalls: 1, wantRightCalls: 2, wantVerify: 2, wantReviews: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root := initSoloGitRepo(t)
			wf := workflow.NewService()
			defer wf.Close()
			left := workflow.TaskNode{ID: "left", Title: "Left", CanEditFiles: true}
			right := workflow.TaskNode{ID: "right", Title: "Right", CanEditFiles: true}
			rightTarget := "verify"
			if tc.staggered {
				rightTarget = "review"
				right.OrderIndex = 5
			}
			if tc.owned {
				left.OwnedPathPrefixes = []string{"left.go"}
				right.OwnedPathPrefixes = []string{"right.go"}
			}
			_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
				WorkspaceRoot: root, ID: tc.name, Title: tc.name, Objective: "two-writer remediation",
				Nodes: []workflow.TaskNode{
					left,
					right,
					{ID: "verify", Title: "Verify", NodeKind: workflow.NodeKindVerify},
					{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview, MaxRetries: 1},
				},
				Edges: []workflow.TaskEdge{
					{FromNodeID: "left", ToNodeID: "verify"},
					{FromNodeID: "right", ToNodeID: rightTarget},
					{FromNodeID: "verify", ToNodeID: "review"},
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			leftCalls, rightCalls, verifyCalls, reviewCalls := 0, 0, 0, 0
			fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
				switch {
				case strings.Contains(in.UserPrompt, "Node `left`"):
					leftCalls++
					if leftCalls == 1 {
						writeSoloFile(t, root, "left.go", "left-ok")
					}
					// On remediation left intentionally makes no edits because finding is in right.go.
					return soloSuccess("left done", "file:left.go")
				case strings.Contains(in.UserPrompt, "Node `right`"):
					rightCalls++
					if rightCalls == 1 {
						writeSoloFile(t, root, "right.go", "right-bad")
					} else if tc.rightEdits {
						if !strings.Contains(in.UserPrompt, "right.go:1") {
							t.Errorf("missing finding for right writer: %s", in.UserPrompt)
						}
						writeSoloFile(t, root, "right.go", "right-fixed")
					}
					return soloSuccess("right done", "file:right.go")
				case strings.Contains(in.UserPrompt, "Node `verify`"):
					verifyCalls++
					return soloSuccess("verified")
				default:
					reviewCalls++
					findings := []workflow.ReviewFinding{}
					if reviewCalls == 1 {
						findings = append(findings, workflow.ReviewFinding{Severity: "hard", Location: "right.go:1", Evidence: "right broken", Fix: "fix right.go"})
					}
					return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": findings}}, nil
				}
			}}

			res, err := (&SoloService{Workflow: wf}).Run(ctx, SoloRunInput{
				WorkspaceRoot: root, WorkItemID: tc.name, IsolationMode: workflow.IsolationDirect, RunnerOverride: fake, MaxIterations: 15,
			})
			if err != nil || res.Run.Status != tc.wantStatus {
				t.Fatalf("status=%s want=%s note=%s err=%v", res.Run.Status, tc.wantStatus, res.FinalNote, err)
			}
			if leftCalls != tc.wantLeftCalls || rightCalls != tc.wantRightCalls || verifyCalls != tc.wantVerify || reviewCalls != tc.wantReviews {
				t.Fatalf("calls left=%d(%d) right=%d(%d) verify=%d(%d) review=%d(%d)",
					leftCalls, tc.wantLeftCalls, rightCalls, tc.wantRightCalls, verifyCalls, tc.wantVerify, reviewCalls, tc.wantReviews)
			}
		})
	}
}

func TestSoloRemediationPreservesProtectedWriterOutcome(t *testing.T) {
	for _, tc := range []struct {
		name             string
		blockerKind      string
		blockedReason    string
		wantRunStatus    string
		wantFailureClass string
	}{
		{name: "permission", blockerKind: "permission", blockedReason: "sandbox denied write to /etc/hosts", wantRunStatus: "blocked", wantFailureClass: "permission-blocked"},
		{name: "needs-input", blockerKind: "needs-input", blockedReason: "operator must choose migration strategy", wantRunStatus: "human-gate", wantFailureClass: "safety-gate"},
		{name: "environment", blockerKind: "environment", blockedReason: "docker daemon unavailable", wantRunStatus: "blocked", wantFailureClass: "environment-error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root := initSoloGitRepo(t)
			wf := workflow.NewService()
			defer wf.Close()
			const id = "protected-writer"
			_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
				WorkspaceRoot: root, ID: id, Title: "Protected", Objective: "preserve protected writer failures",
				Nodes: []workflow.TaskNode{
					{ID: "edit", Title: "Edit", CanEditFiles: true, MaxRetries: 1},
					{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview, MaxRetries: 1},
				},
				Edges: []workflow.TaskEdge{{FromNodeID: "edit", ToNodeID: "review"}},
			})
			if err != nil {
				t.Fatal(err)
			}

			edits := 0
			fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
				if strings.Contains(in.UserPrompt, "Node `edit`") {
					edits++
					if edits == 1 {
						writeSoloFile(t, root, "feature.go", "initial")
						return soloSuccess("initial edit", "file:feature.go")
					}
					// Remediation writer hits a protected blocker without making edits.
					return runner.RunTurnResult{ParsedJSON: map[string]any{
						"outcome":      "blocked",
						"summary":      tc.blockedReason,
						"nextAction":   "resolve blocker",
						"evidenceRefs": []any{},
						"filesTouched": []any{},
						"selfReport": map[string]any{
							"progressMade":  false,
							"blockedReason": tc.blockedReason,
							"blockerKind":   tc.blockerKind,
							"summary":       tc.blockedReason,
						},
					}}, nil
				}
				return runner.RunTurnResult{ParsedJSON: map[string]any{
					"verdict":   "changes-requested",
					"standards": []workflow.ReviewFinding{{Severity: "hard", Location: "feature.go:1", Evidence: "bad", Fix: "fix"}},
					"spec":      []any{},
				}}, nil
			}}

			res, err := (&SoloService{Workflow: wf}).Run(ctx, SoloRunInput{
				WorkspaceRoot: root, WorkItemID: id, IsolationMode: workflow.IsolationDirect, RunnerOverride: fake, MaxIterations: 10,
			})
			if err != nil || res.Run.Status != tc.wantRunStatus || edits != 2 {
				t.Fatalf("status=%s want=%s edits=%d note=%s err=%v", res.Run.Status, tc.wantRunStatus, edits, res.FinalNote, err)
			}
			if !strings.Contains(res.FinalNote, tc.blockedReason) || strings.Contains(res.FinalNote, "left scoped tree unchanged") {
				t.Fatalf("diagnostic was overwritten: %q", res.FinalNote)
			}
			snap, err := InspectRun(ctx, wf, root, res.Run.ID, id)
			if err != nil {
				t.Fatal(err)
			}
			last := snap.Turns[len(snap.Turns)-1]
			if last.FailureClass != tc.wantFailureClass {
				t.Fatalf("failureClass=%s want=%s turn=%+v", last.FailureClass, tc.wantFailureClass, last)
			}
		})
	}
}

func TestSoloSingleScopedWriterUnmatchedFindingHumanGate(t *testing.T) {
	ctx := context.Background()
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()

	const id = "solo-single-scoped"
	_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: root, ID: id, Title: "Single scoped", Objective: "fail closed on unmatched hard finding",
		Nodes: []workflow.TaskNode{
			{ID: "left", Title: "Left", CanEditFiles: true, OwnedPathPrefixes: []string{"left.go"}},
			{ID: "verify", Title: "Verify", NodeKind: workflow.NodeKindVerify},
			{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview, MaxRetries: 2},
		},
		Edges: []workflow.TaskEdge{
			{FromNodeID: "left", ToNodeID: "verify"},
			{FromNodeID: "verify", ToNodeID: "review"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	leftCalls, verifyCalls, reviewCalls := 0, 0, 0
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		switch {
		case strings.Contains(in.UserPrompt, "Node `left`"):
			leftCalls++
			writeSoloFile(t, root, "left.go", "package main\n")
			return soloSuccess("edited left.go", "file:left.go")
		case strings.Contains(in.UserPrompt, "Node `verify`"):
			verifyCalls++
			return soloSuccess("verified")
		default:
			reviewCalls++
			return runner.RunTurnResult{ParsedJSON: map[string]any{
				"verdict":   "changes-requested",
				"standards": []any{},
				"spec":      []workflow.ReviewFinding{{Severity: "hard", Location: "right.go:1", Evidence: "wrong file", Fix: "fix right.go"}},
			}}, nil
		}
	}}

	res, err := (&SoloService{Workflow: wf}).Run(ctx, SoloRunInput{
		WorkspaceRoot: root, WorkItemID: id, IsolationMode: workflow.IsolationDirect, RunnerOverride: fake, MaxIterations: 10,
	})
	if err != nil || res.Run.Status != "human-gate" {
		t.Fatalf("expected human-gate, got status=%s note=%s err=%v", res.Run.Status, res.FinalNote, err)
	}
	if leftCalls != 1 || verifyCalls != 1 || reviewCalls != 1 {
		t.Fatalf("scoped writer must not be re-dispatched for out-of-scope finding: left=%d verify=%d review=%d", leftCalls, verifyCalls, reviewCalls)
	}
}

func TestSoloReviewerTreeAlivePrecedesChangesRequestedVerdict(t *testing.T) {
	for _, tc := range []struct {
		name     string
		timedOut bool
	}{
		{name: "tree-alive-without-timeout", timedOut: false},
		{name: "tree-alive-with-timeout", timedOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root := initSoloGitRepo(t)
			wf := workflow.NewService()
			defer wf.Close()

			const id = "reviewer-tree-alive"
			_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
				WorkspaceRoot: root, ID: id, Title: "TreeAlive review", Objective: "process safety precedes verdict",
				Nodes: []workflow.TaskNode{
					{ID: "edit", Title: "Edit", CanEditFiles: true},
					{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview, MaxRetries: 2},
				},
				Edges: []workflow.TaskEdge{{FromNodeID: "edit", ToNodeID: "review"}},
			})
			if err != nil {
				t.Fatal(err)
			}

			edits, reviews := 0, 0
			fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
				if strings.Contains(in.UserPrompt, "Node `edit`") {
					edits++
					writeSoloFile(t, root, "feature.go", "v1")
					return soloSuccess("edited", "file:feature.go")
				}
				reviews++
				return runner.RunTurnResult{
					TimedOut:  tc.timedOut,
					TreeAlive: true,
					ChildPID:  42424,
					ParsedJSON: map[string]any{
						"verdict":   "changes-requested",
						"standards": []workflow.ReviewFinding{{Severity: "hard", Location: "feature.go:1", Evidence: "bad", Fix: "fix"}},
						"spec":      []any{},
					},
				}, nil
			}}

			res, err := (&SoloService{Workflow: wf}).Run(ctx, SoloRunInput{
				WorkspaceRoot: root, WorkItemID: id, IsolationMode: workflow.IsolationDirect, RunnerOverride: fake, MaxIterations: 10,
			})
			if err != nil || res.Run.Status != "blocked" {
				t.Fatalf("expected blocked/stopped run on TreeAlive reviewer, got status=%s note=%s err=%v", res.Run.Status, res.FinalNote, err)
			}
			if edits != 1 || reviews != 1 {
				t.Fatalf("expected ZERO writers reopened (edits=1, reviews=1), got edits=%d reviews=%d", edits, reviews)
			}
			snap, err := InspectRun(ctx, wf, root, res.Run.ID, id)
			if err != nil {
				t.Fatal(err)
			}
			last := snap.Turns[len(snap.Turns)-1]
			if last.FailureClass != "runtime-error" || last.Outcome != OutcomeBlocked {
				t.Fatalf("expected runtime-error/blocked turn, got %+v", last)
			}
			if snap.WorkItem.Nodes[0].Status != workflow.NodeDone {
				t.Fatalf("writer node must stay done (never reopened), got %+v", snap.WorkItem.Nodes[0])
			}
		})
	}
}
