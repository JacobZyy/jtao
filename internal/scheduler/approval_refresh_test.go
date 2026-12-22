package scheduler

import (
	"context"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestSoloApprovalRefresh(t *testing.T) {
	for _, scenario := range []string{"rebase", "rebase-verify-failure", "late-edit", "late-edit-remediation"} {
		t.Run(scenario, func(t *testing.T) {
			remediate := scenario == "late-edit-remediation"
			ctx := context.Background()
			root := initSoloGitRepo(t)
			wf := workflow.NewService()
			defer wf.Close()
			nodes := []workflow.TaskNode{
				{ID: "edit", Title: "Edit", CanEditFiles: true},
				{ID: "check", Title: "Verify", NodeKind: workflow.NodeKindVerify, VerifySpec: &workflow.VerifyCommandSpec{Command: "git", Args: []string{"status", "--short"}}},
				{ID: "inspect", Title: "Inspect", NodeKind: workflow.NodeKindReview},
			}
			verifyFailure := scenario == "rebase-verify-failure"
			if verifyFailure {
				nodes[1].VerifySpec = &workflow.VerifyCommandSpec{Command: "sh", Args: []string{"-c", "test ! -f primary || grep -q fixed feature"}}
			}
			edges := []workflow.TaskEdge{{FromNodeID: "edit", ToNodeID: "check"}, {FromNodeID: "check", ToNodeID: "inspect"}}
			lateEdit := strings.HasPrefix(scenario, "late-edit")
			if lateEdit {
				nodes = append(nodes, workflow.TaskNode{ID: "late", Title: "Late edit", CanEditFiles: true})
				edges = append(edges, workflow.TaskEdge{FromNodeID: "inspect", ToNodeID: "late"})
			}
			_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: "refresh", Title: "refresh", Objective: "deliver feature", Nodes: nodes, Edges: edges})
			if err != nil {
				t.Fatal(err)
			}
			reviews := 0
			var trees []string
			fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
				cwd := in.ExecutionCwd
				switch {
				case strings.Contains(in.UserPrompt, "Frozen diff"), strings.Contains(in.UserPrompt, "Incremental diff"):
					reviews++
					if strings.Contains(in.UserPrompt, "Incremental diff") && (!remediate || reviews != 3 || !strings.Contains(in.UserPrompt, "add detail")) {
						t.Fatalf("unexpected incremental review: %s", in.UserPrompt)
					}
					if in.SandboxMode != "read-only" || !strings.Contains(in.UserPrompt, "+feature") || strings.Contains(in.UserPrompt, "+upstream") {
						t.Fatalf("unexpected review: %s", in.UserPrompt)
					}
					tree, e := runner.ScopedTree(cwd, "")
					if e != nil {
						t.Fatal(e)
					}
					trees = append(trees, tree)
					if reviews == 1 && !lateEdit {
						writeSoloFile(t, root, "primary", "upstream\n")
						soloGit(t, root, "add", "primary")
						soloGit(t, root, "commit", "-m", "advance primary")
					}
					if remediate && reviews == 2 {
						return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "changes-requested", "standards": []any{}, "spec": []workflow.ReviewFinding{{Location: "feature:1", Severity: "hard", Evidence: "missing detail", Fix: "add detail"}}}}, nil
					}
					return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": []any{}}}, nil
				case strings.Contains(in.UserPrompt, "Node `edit`"):
					if reviews == 0 {
						writeSoloFile(t, cwd, "feature", "feature\n")
					} else {
						if !strings.Contains(in.UserPrompt, "add detail") {
							t.Fatal("missing remediation feedback")
						}
						writeSoloFile(t, cwd, "feature", "feature detail\n")
					}
				case strings.Contains(in.UserPrompt, "Node `check`"):
					if !verifyFailure || !strings.Contains(in.UserPrompt, "Host pre-verification failed") {
						t.Fatal("unexpected verify turn")
					}
					writeSoloFile(t, cwd, "feature", "feature fixed\n")
				case strings.Contains(in.UserPrompt, "Node `integrate`"):
					soloGit(t, cwd, "add", "feature")
					if lateEdit {
						soloGit(t, cwd, "add", "late")
					}
					soloGit(t, cwd, "commit", "-m", "deliver feature")
				case strings.Contains(in.UserPrompt, "Node `late`"):
					writeSoloFile(t, cwd, "late", "late\n")
				default:
					t.Fatalf("unexpected model call: %s", in.UserPrompt)
				}
				return soloSuccess("ok")
			}}
			res, err := (&SoloService{Workflow: wf}).Run(ctx, SoloRunInput{WorkspaceRoot: root, WorkItemID: "refresh", DeliveryMode: workflow.DeliveryLocalOnly, RunnerOverride: fake})
			wantReviews := 2
			if remediate {
				wantReviews++
			}
			if err != nil || res.Run.Status != "done" || reviews != wantReviews || trees[0] == trees[1] {
				t.Fatalf("reviews=%d status=%s %s %v", reviews, res.Run.Status, res.FinalNote, err)
			}
			finalTree := trees[len(trees)-1]
			tree, e := runner.ScopedTree(root, "HEAD")
			if e != nil || tree != finalTree || !res.Run.Worktree.Integrated {
				t.Fatalf("primary tree %s want %s: %v", tree, finalTree, e)
			}
			d, err := wf.GetWorkItem(ctx, root, "refresh")
			if err != nil {
				t.Fatal(err)
			}
			if err := checkApprovals(d.Nodes, finalTree, d.Edges); err != nil {
				t.Fatal(err)
			}
			refs := d.Nodes[1].EvidenceRefs
			if verifyFailure {
				// The failed precheck is historical evidence alongside the passing receipt.
				if len(refs) < 3 {
					t.Fatalf("missing remediation evidence: %v", refs)
				}
				return
			}
			if len(refs) != len(trees) {
				t.Fatalf("verify evidence %v", refs)
			}
			for i, want := range trees {
				r, e := wf.GetReceipt(ctx, root, refs[i])
				if e != nil || r == nil || r.TreeHash != want {
					t.Fatalf("receipt %v want %s: %v", r, want, e)
				}
			}
		})
	}
}

func TestApprovalRefreshRequiresOnlyStaleness(t *testing.T) {
	nodes := []workflow.TaskNode{
		{ID: "verify", NodeKind: workflow.NodeKindVerify, Status: workflow.NodeDone, Handoff: &workflow.NodeHandoff{TreeHash: "old"}},
		{ID: "review", NodeKind: workflow.NodeKindReview, Status: workflow.NodeDone, Handoff: &workflow.NodeHandoff{TreeHash: "old"}},
	}
	for _, verdict := range []*workflow.ReviewVerdict{nil, {TreeHash: "old", Verdict: "changes-requested", Standards: []workflow.ReviewFinding{}, Spec: []workflow.ReviewFinding{}}} {
		nodes[1].Handoff.ReviewVerdict = verdict
		err := checkApprovals(nodes, "new", nil)
		if _, ok := err.(*staleApprovals); ok || err == nil {
			t.Fatalf("invalid verdict eligible for refresh: %v", err)
		}
	}
	stale := checkApprovals(nodes[:1], "new", nil)
	refresh := approvalRefresh{cycles: 2}
	if retry, err := refresh.retry(context.Background(), "", "", nil, stale); retry || err != stale {
		t.Fatal("refresh budget exceeded")
	}
}

func TestSoloAgentVerifySealsPostTurnTree(t *testing.T) {
	ctx := context.Background()
	root := initSoloGitRepo(t)
	wf := workflow.NewService()
	defer wf.Close()
	_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: root, ID: "agent-verify", Title: "verify", Objective: "verify", Nodes: []workflow.TaskNode{{ID: "check", Title: "Verify", NodeKind: workflow.NodeKindVerify}}})
	if err != nil {
		t.Fatal(err)
	}
	fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
		writeSoloFile(t, in.ExecutionCwd, "result", "updated")
		return soloSuccess("verified")
	}}
	svc := &SoloService{Workflow: wf}
	res, err := svc.Run(ctx, SoloRunInput{WorkspaceRoot: root, WorkItemID: "agent-verify", IsolationMode: workflow.IsolationDirect, RunnerOverride: fake})
	if err != nil || res.Run.Status != "done" {
		t.Fatalf("%s %v", res.FinalNote, err)
	}
	if err := svc.checkSoloApprovals(ctx, root, "agent-verify", root, ""); err != nil {
		t.Fatal(err)
	}
}

func TestSoloApprovedReviewReuseABA(t *testing.T) {
	t.Run("refresh", func(t *testing.T) {
		ctx := context.Background()
		root := initSoloGitRepo(t)
		wf := workflow.NewService()
		defer wf.Close()
		const id = "solo-aba-refresh"
		_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
			WorkspaceRoot: root, ID: id, Title: "Solo ABA refresh", Objective: "reuse A across A->B->A refresh",
			Nodes: []workflow.TaskNode{
				{ID: "edit", Title: "Edit", CanEditFiles: true},
				{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview},
				{ID: "late", Title: "Late", CanEditFiles: true},
			},
			Edges: []workflow.TaskEdge{
				{FromNodeID: "edit", ToNodeID: "review"},
				{FromNodeID: "review", ToNodeID: "late"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		reviewCalls := 0
		var reviewedTrees []string
		fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			switch {
			case strings.Contains(in.UserPrompt, "Node `edit`"):
				writeSoloFile(t, in.ExecutionCwd, "feature.go", "state-A\n")
				return soloSuccess("state A", "file:feature.go")
			case strings.Contains(in.UserPrompt, "Node `late`"):
				writeSoloFile(t, in.ExecutionCwd, "feature.go", "state-B\n")
				return soloSuccess("state B", "file:feature.go")
			case strings.Contains(in.UserPrompt, "Node `integrate`"):
				soloGit(t, in.ExecutionCwd, "add", "feature.go")
				soloGit(t, in.ExecutionCwd, "commit", "-m", "deliver")
				return soloSuccess("integrate")
			case strings.Contains(in.UserPrompt, "Frozen diff"):
				reviewCalls++
				tree, e := runner.ScopedTree(in.ExecutionCwd, "")
				if e != nil {
					t.Fatal(e)
				}
				reviewedTrees = append(reviewedTrees, tree)
				// After passing review on B (call 2), revert file back to A so integration
				// refreshes approvals on A and must reuse the cached A approval with 0 new model calls.
				if reviewCalls == 2 {
					writeSoloFile(t, in.ExecutionCwd, "feature.go", "state-A\n")
				}
				return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": []any{}}}, nil
			default:
				t.Fatalf("unexpected prompt: %s", in.UserPrompt)
				return runner.RunTurnResult{}, nil
			}
		}}

		res, err := (&SoloService{Workflow: wf}).Run(ctx, SoloRunInput{
			WorkspaceRoot: root, WorkItemID: id, DeliveryMode: workflow.DeliveryLocalOnly, RunnerOverride: fake, MaxIterations: 15,
		})
		if err != nil || res.Run.Status != "done" {
			t.Fatalf("expected done, got status=%s note=%s err=%v", res.Run.Status, res.FinalNote, err)
		}
		if reviewCalls != 2 || len(reviewedTrees) != 2 || reviewedTrees[0] == reviewedTrees[1] {
			t.Fatalf("expected exactly 2 reviewer calls (A and B, reusing A on third check), got calls=%d trees=%v", reviewCalls, reviewedTrees)
		}
	})

	t.Run("resume", func(t *testing.T) {
		ctx := context.Background()
		root := initSoloGitRepo(t)
		wf := workflow.NewService()
		defer wf.Close()
		const id = "solo-aba-resume"
		_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
			WorkspaceRoot: root, ID: id, Title: "Solo ABA resume", Objective: "reuse A across A->B->C(reject)->resume on A",
			Nodes: []workflow.TaskNode{
				{ID: "edit", Title: "Edit", CanEditFiles: true},
				{ID: "review", Title: "Review", NodeKind: workflow.NodeKindReview, MaxRetries: 1, RetryCount: 1},
				{ID: "late", Title: "Late", CanEditFiles: true},
			},
			Edges: []workflow.TaskEdge{
				{FromNodeID: "edit", ToNodeID: "review"},
				{FromNodeID: "review", ToNodeID: "late"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		reviewCalls := 0
		var worktreePath string
		fake := stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			worktreePath = in.ExecutionCwd
			switch {
			case strings.Contains(in.UserPrompt, "Node `edit`"):
				writeSoloFile(t, in.ExecutionCwd, "feature.go", "state-A\n")
				return soloSuccess("state A", "file:feature.go")
			case strings.Contains(in.UserPrompt, "Node `late`"):
				writeSoloFile(t, in.ExecutionCwd, "feature.go", "state-B\n")
				return soloSuccess("state B", "file:feature.go")
			case strings.Contains(in.UserPrompt, "Node `integrate`"):
				soloGit(t, in.ExecutionCwd, "add", "feature.go")
				soloGit(t, in.ExecutionCwd, "commit", "-m", "deliver")
				return soloSuccess("integrate")
			case strings.Contains(in.UserPrompt, "Frozen diff"):
				reviewCalls++
				if reviewCalls == 2 {
					// After passing on B, mutate to C so next refresh hits C and rejects.
					writeSoloFile(t, in.ExecutionCwd, "feature.go", "state-C\n")
					return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": []any{}}}, nil
				}
				if reviewCalls == 3 {
					return runner.RunTurnResult{ParsedJSON: map[string]any{
						"verdict":   "changes-requested",
						"standards": []workflow.ReviewFinding{{Severity: "hard", Location: "feature.go:1", Evidence: "bad C", Fix: "revert"}},
						"spec":      []any{},
					}}, nil
				}
				return runner.RunTurnResult{ParsedJSON: map[string]any{"verdict": "pass", "standards": []any{}, "spec": []any{}}}, nil
			default:
				t.Fatalf("unexpected prompt: %s", in.UserPrompt)
				return runner.RunTurnResult{}, nil
			}
		}}

		svc := &SoloService{Workflow: wf}
		res, err := svc.Run(ctx, SoloRunInput{
			WorkspaceRoot: root, WorkItemID: id, DeliveryMode: workflow.DeliveryLocalOnly, RunnerOverride: fake, MaxIterations: 15,
		})
		if err != nil || res.Run.Status != "human-gate" || reviewCalls != 3 {
			t.Fatalf("expected human-gate after A(pass)->B(pass)->C(reject), got status=%s calls=%d note=%s err=%v", res.Run.Status, reviewCalls, res.FinalNote, err)
		}

		// Externally revert worktree back to A and resume: must reuse cached passing approval for A with 0 new reviewer calls.
		writeSoloFile(t, worktreePath, "feature.go", "state-A\n")
		resumed, err := svc.Resume(ctx, root, res.Run.ID, 20, 0, PacingConfig{}, fake)
		if err != nil || resumed.Run.Status != "done" || reviewCalls != 3 {
			t.Fatalf("expected resume on A to reuse cached approval with 0 new calls, got status=%s calls=%d note=%s err=%v", resumed.Run.Status, reviewCalls, resumed.FinalNote, err)
		}
	})
}
