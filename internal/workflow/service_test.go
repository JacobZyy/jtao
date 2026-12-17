package workflow

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyClassifyExplicitIntentsAndNoProseGuessing(t *testing.T) {
	svc := NewService()
	defer svc.Close()

	// Free prose without explicit intent falls back to deterministic guarded (never guessed as read-only or planned).
	d := svc.ClassifyPolicy(PolicyClassifyInput{
		Message: "please explain why checkout fails and maybe refactor everything",
	})
	if d.Disposition != DispositionGuarded || d.Persistence != PersistNone || d.ExecutionHost != HostSingle {
		t.Fatalf("unexpected default guarded decision: %+v", d)
	}

	// Explicit /direct is direct.
	dDirect := svc.ClassifyPolicy(PolicyClassifyInput{Message: "/direct inspect config"})
	if dDirect.Disposition != DispositionDirect {
		t.Fatalf("expected direct, got %+v", dDirect)
	}

	// Explicit /team creates planned work targeting team host.
	dTeam := svc.ClassifyPolicy(PolicyClassifyInput{Message: "/team implement checkout"})
	if dTeam.Disposition != DispositionPlanned || dTeam.ExecutionHost != HostTeam || dTeam.Persistence != PersistCreate {
		t.Fatalf("unexpected team decision: %+v", dTeam)
	}

	// Resume without active work item is blocked.
	dMissing := svc.ClassifyPolicy(PolicyClassifyInput{Message: "继续"})
	if dMissing.Disposition != DispositionBlocked || dMissing.Continuation != "missing" {
		t.Fatalf("expected blocked missing resume, got %+v", dMissing)
	}

	// Same-session ack reuses active item; cross-session ack is noop.
	active := &WorkItem{ID: "wi-1", Status: WorkExecuting, Route: "harness", OriginClient: "codex", OriginSessionID: "sess-1"}
	dSame := svc.ClassifyPolicy(PolicyClassifyInput{Message: "好的", Client: "codex", SessionID: "sess-1", ActiveItem: active})
	if dSame.Persistence != PersistReuse || dSame.Continuation != "same-session-ack" {
		t.Fatalf("expected same-session reuse, got %+v", dSame)
	}
	dDiff := svc.ClassifyPolicy(PolicyClassifyInput{Message: "好的", Client: "codex", SessionID: "sess-2", ActiveItem: active})
	if dDiff.Disposition != DispositionNoop {
		t.Fatalf("expected cross-session ack noop, got %+v", dDiff)
	}
}

func TestDAGCycleValidationAndBlueprintExpansion(t *testing.T) {
	svc := NewService()
	defer svc.Close()

	// Cycle must fail.
	err := ValidateGraph(
		[]TaskNode{{ID: "a"}, {ID: "b"}},
		[]TaskEdge{{FromNodeID: "a", ToNodeID: "b"}, {FromNodeID: "b", ToNodeID: "a"}},
	)
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected cycle error, got %v", err)
	}

	// Unsafe workItemId path traversal must fail closed.
	if _, err := CanonicalWorkItemID("../../etc/passwd"); err == nil {
		t.Fatalf("expected path traversal rejection")
	}

	// Feature blueprint expands into plan -> implement -> verify -> [review, security] -> merge.final-checks.
	nodes, edges, err := svc.ExpandBlueprint("feature", "Build payment gateway")
	if err != nil {
		t.Fatalf("ExpandBlueprint feature failed: %v", err)
	}
	if err := ValidateGraph(nodes, edges); err != nil {
		t.Fatalf("expanded feature graph invalid: %v", err)
	}
	hasMergeGate := false
	for _, n := range nodes {
		if n.NodeKind == NodeKindMergeGate && n.ID == "merge.final-checks" {
			hasMergeGate = true
		}
	}
	if !hasMergeGate {
		t.Fatalf("expected auto-synthesized merge.final-checks node, got %+v", nodes)
	}
}

func TestVerifySpecShellWildcards(t *testing.T) {
	for _, tc := range []struct {
		command string
		args    []string
		reject  bool
	}{
		{"/bin/zsh", []string{"-c", "CI=1 pnpm exec eslint src/**/*.ts"}, true},
		{"zsh", []string{"-lc", "echo '*.go' && check src/?.go"}, true},
		{"zsh", []string{"-o", "pipefail", "-c", "--", "check *.go"}, true},
		{"fish", []string{"-c", "check --pattern=*.ts"}, true},
		{"fish", []string{"-ccheck *.ts"}, true},
		{"fish", []string{"--command=check *.ts"}, true},
		{"/usr/local/bin/fish", []string{"--command", "check a?b"}, true},
		{"fish", []string{"-c", "echo ok", "-c", "check *.ts"}, true},
		{"zsh", []string{"-f", "-c", "echo ok # ignore *\ncheck *.go"}, true},
		{"zsh", []string{"-c", `check '*.ts' "a?b" \\*`}, true},
		{"zsh", []string{"-c", `check '*.ts' "a?b" \* \? && exit $?`}, false},
		{"fish", []string{"-c", `check "src/**" 'file?' # *`}, false},
		{"zsh", []string{"-c", `check "$1"`, "zsh", "*.ts"}, false},
		{"zsh", []string{"check.zsh", "-c", "*.ts"}, false},
		{"pnpm", []string{"exec", "eslint", "src/**/*.ts"}, false},
		{"python", []string{"-c", "print(2 * 3)"}, false},
	} {
		spec := &VerifyCommandSpec{Command: tc.command, Args: tc.args, Env: map[string]string{"FILTER": "*?"}}
		err := ValidateGraph([]TaskNode{{ID: "lint", VerifySpec: spec}}, nil)
		if tc.reject {
			if err == nil || !strings.Contains(err.Error(), "lint") || !strings.Contains(err.Error(), "command + args + env") {
				t.Errorf("expected actionable wildcard error for %s %q, got %v", tc.command, tc.args, err)
			}
		} else if err != nil {
			t.Errorf("unexpected rejection for %s %q: %v", tc.command, tc.args, err)
		}
	}
}

func TestCreateWorkItemRejectsInvalidVerifySpecBeforePersistence(t *testing.T) {
	svc := NewService()
	defer svc.Close()
	ws := t.TempDir()
	for _, spec := range []VerifyCommandSpec{
		{Command: "/bin/zsh", Args: []string{"-c", "check *.go"}},
		{Command: "go", Env: map[string]string{"": "bad"}},
		{Command: "go", Env: map[string]string{"A=B": "bad"}},
		{Command: "go", Env: map[string]string{"A": "bad\x00value"}},
	} {
		_, err := svc.CreateWorkItem(t.Context(), CreateWorkItemInput{
			WorkspaceRoot: ws, Title: "unsafe", Nodes: []TaskNode{{ID: "verify", VerifySpec: &spec}},
		})
		if err == nil || !strings.Contains(err.Error(), "verifySpec") {
			t.Fatalf("expected spec rejection for %+v, got %v", spec, err)
		}
	}
	if item, err := svc.GetWorkItem(t.Context(), ws, "unsafe"); err != nil || item != nil {
		t.Fatalf("invalid WorkItem was persisted: %+v, %v", item, err)
	}
}

func TestWorkItemReceiptGatedProgressionAndMarkdownProjection(t *testing.T) {
	ctx := context.Background()
	svc := NewService()
	defer svc.Close()
	ws := t.TempDir()

	specA := &VerifyCommandSpec{Command: "go", Args: []string{"test", "./a"}, ExpectedExitCode: 0}
	specB := &VerifyCommandSpec{Command: "go", Args: []string{"test", "./b"}, ExpectedExitCode: 0}

	detail, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot:  ws,
		ID:             "checkout-refactor",
		Title:          "Checkout refactor",
		Objective:      "Reject invalid checkout input then generate receipt",
		SetActive:      true,
		ExportMarkdown: true,
		Nodes: []TaskNode{
			{ID: "node-a", Title: "Reject invalid input", CanEditFiles: true, VerifySpec: specA, MaxRetries: 1},
			{ID: "node-b", Title: "Generate receipt", CanEditFiles: true, VerifySpec: specB, MaxRetries: 1},
		},
		Edges: []TaskEdge{{FromNodeID: "node-a", ToNodeID: "node-b"}},
	})
	if err != nil {
		t.Fatalf("CreateWorkItem failed: %v", err)
	}
	if !strings.HasPrefix(detail.PlanMDPath, ".jtao/workflow/plans/") {
		t.Fatalf("expected markdown projection under .jtao/workflow/plans/, got %q", detail.PlanMDPath)
	}
	if _, err := os.Stat(filepath.Join(ws, filepath.FromSlash(detail.PlanMDPath))); err != nil {
		t.Fatalf("markdown projection missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws, "docs", "plans")); !os.IsNotExist(err) {
		t.Fatalf("ExportMarkdown must not pollute repository docs/plans/")
	}

	// Only node-a is ready initially.
	ready, err := svc.ListReadyNodes(ctx, ws, detail.ID)
	if err != nil || len(ready) != 1 || ready[0].ID != "node-a" {
		t.Fatalf("expected only node-a ready, got err=%v ready=%+v", err, ready)
	}

	// Claim node-a.
	claimA, err := svc.ClaimNode(ctx, ws, detail.ID, "")
	if err != nil || claimA == nil || claimA.Node.ID != "node-a" || claimA.ExecutionToken == "" {
		t.Fatalf("ClaimNode failed: err=%v claim=%+v", err, claimA)
	}

	// Submitting with wrong token must be rejected.
	if _, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot:  ws,
		WorkItemID:     detail.ID,
		NodeID:         "node-a",
		ExecutionToken: "exec:forged",
		Status:         "pass",
	}); err == nil {
		t.Fatalf("expected forged token rejection")
	}

	// Submitting placeholder ref must be rejected.
	if _, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot:  ws,
		WorkItemID:     detail.ID,
		NodeID:         "node-a",
		ExecutionToken: claimA.ExecutionToken,
		Status:         "pass",
		EvidenceRefs:   []string{"receipt:placeholder"},
	}); err == nil {
		t.Fatalf("expected placeholder ref rejection")
	}

	// Real failing receipt -> retry within budget (maxRetries=1).
	failRec, err := svc.RecordReceipt(ctx, ws, ExecutionReceipt{
		WorkItemID: detail.ID,
		NodeID:     "node-a",
		Command:    "go",
		Args:       []string{"test", "./a"},
		Cwd:        ws,
		ExitCode:   1,
	})
	if err != nil {
		t.Fatalf("RecordReceipt failRec failed: %v", err)
	}
	retryRes, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot:  ws,
		WorkItemID:     detail.ID,
		NodeID:         "node-a",
		ExecutionToken: claimA.ExecutionToken,
		Status:         "pass",
		ReceiptID:      failRec.ID,
	})
	if err != nil || retryRes.Decision != DecisionRetry || retryRes.Node.RetryCount != 1 {
		t.Fatalf("expected retry decision, got err=%v res=%+v", err, retryRes)
	}

	// Re-claim node-a and submit real passing receipt -> unlocks node-b.
	claimA2, err := svc.ClaimNode(ctx, ws, detail.ID, "node-a")
	if err != nil || claimA2 == nil {
		t.Fatalf("re-claim node-a failed: %v", err)
	}
	passRecA, err := svc.RecordReceipt(ctx, ws, ExecutionReceipt{
		WorkItemID: detail.ID,
		NodeID:     "node-a",
		Command:    "go",
		Args:       []string{"test", "./a"},
		Cwd:        ws,
		ExitCode:   0,
	})
	if err != nil {
		t.Fatalf("RecordReceipt passRecA failed: %v", err)
	}
	advA, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot:  ws,
		WorkItemID:     detail.ID,
		NodeID:         "node-a",
		ExecutionToken: claimA2.ExecutionToken,
		Status:         "pass",
		ReceiptID:      passRecA.ID,
	})
	if err != nil || advA.Decision != DecisionContinue || len(advA.NextNodeIDs) != 1 || advA.NextNodeIDs[0] != "node-b" {
		t.Fatalf("expected continue -> node-b, got err=%v res=%+v", err, advA)
	}

	// DoneGate must still reject while node-b is pending.
	if _, err := svc.SetWorkItemStatus(ctx, ws, detail.ID, WorkDone, false); err == nil {
		t.Fatalf("expected DoneGate to block premature completion")
	}

	// Complete node-b -> entire WorkItem completes.
	claimB, err := svc.ClaimNode(ctx, ws, detail.ID, "")
	if err != nil || claimB == nil || claimB.Node.ID != "node-b" {
		t.Fatalf("claim node-b failed: err=%v claim=%+v", err, claimB)
	}
	passRecB, err := svc.RecordReceipt(ctx, ws, ExecutionReceipt{
		WorkItemID: detail.ID,
		NodeID:     "node-b",
		Command:    "go",
		Args:       []string{"test", "./b"},
		Cwd:        ws,
		ExitCode:   0,
	})
	if err != nil {
		t.Fatalf("RecordReceipt passRecB failed: %v", err)
	}
	advB, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot:  ws,
		WorkItemID:     detail.ID,
		NodeID:         "node-b",
		ExecutionToken: claimB.ExecutionToken,
		Status:         "pass",
		ReceiptID:      passRecB.ID,
	})
	if err != nil || advB.Decision != DecisionCompleted {
		t.Fatalf("expected completed, got err=%v res=%+v", err, advB)
	}

	gate, err := svc.EvaluateDoneGate(ctx, ws, detail.ID)
	if err != nil || !gate.OK || gate.NodesDone != 2 {
		t.Fatalf("expected passing DoneGate, got err=%v gate=%+v", err, gate)
	}
}

func TestReceiptExecErrorMigrationAndImmediateBlock(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()

	// Seed a legacy workflow.db whose execution_receipts table predates the exec_error column.
	wfDir := filepath.Join(ws, ".jtao", "workflow")
	if err := os.MkdirAll(filepath.Join(wfDir, "receipts"), 0o755); err != nil {
		t.Fatal(err)
	}
	legacyDB, err := sql.Open("sqlite", filepath.Join(wfDir, "workflow.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacyDB.ExecContext(ctx, `
		CREATE TABLE execution_receipts (
			id TEXT PRIMARY KEY,
			work_item_id TEXT NOT NULL DEFAULT '',
			node_id TEXT NOT NULL DEFAULT '',
			run_id TEXT NOT NULL DEFAULT '',
			command TEXT NOT NULL,
			args_json TEXT NOT NULL,
			cwd TEXT NOT NULL,
			exit_code INTEGER NOT NULL,
			timed_out INTEGER NOT NULL DEFAULT 0,
			duration_ms INTEGER NOT NULL DEFAULT 0,
			stdout_sha256 TEXT NOT NULL DEFAULT '',
			stderr_sha256 TEXT NOT NULL DEFAULT '',
			output_excerpt TEXT NOT NULL DEFAULT '',
			artifact_ref TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		);
		INSERT INTO execution_receipts (id, command, args_json, cwd, exit_code, created_at)
		VALUES ('receipt:legacy', 'cargo', '["test"]', '.', 0, '2026-01-01');
	`); err != nil {
		_ = legacyDB.Close()
		t.Fatal(err)
	}
	_ = legacyDB.Close()

	svc := NewService()
	defer svc.Close()

	spec := &VerifyCommandSpec{Command: "cargo", Args: []string{"test"}, ExpectedExitCode: 0}
	for _, env := range []map[string]string{nil, {}, {"CI": "true"}} {
		expected := *spec
		expected.Env = env
		result, err := svc.VerifyReceipt(ctx, ws, "receipt:legacy", expected)
		if err != nil || result.OK != (len(env) == 0) {
			t.Fatalf("legacy receipt with env %v: %+v, %v", env, result, err)
		}
	}
	detail, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "env-err-check",
		Title:         "Env error check",
		Nodes: []TaskNode{
			{ID: "n1", Title: "Run cargo", CanEditFiles: true, MaxRetries: 2, VerifySpec: spec},
		},
	})
	if err != nil {
		t.Fatalf("CreateWorkItem failed: %v", err)
	}
	claim, err := svc.ClaimNode(ctx, ws, detail.ID, "n1")
	if err != nil || claim == nil {
		t.Fatalf("ClaimNode failed: %v", err)
	}

	rec, err := svc.RecordReceipt(ctx, ws, ExecutionReceipt{
		WorkItemID:    detail.ID,
		NodeID:        "n1",
		Command:       "cargo",
		Args:          []string{"test"},
		Cwd:           ws,
		ExitCode:      -1,
		OutputExcerpt: `verify command "cargo" not found in PATH`,
		ExecError:     `verify command "cargo" not found in PATH`,
	})
	if err != nil {
		t.Fatalf("RecordReceipt after legacy migration failed: %v", err)
	}

	loaded, err := svc.GetReceipt(ctx, ws, rec.ID)
	if err != nil || loaded == nil || loaded.ExecError != `verify command "cargo" not found in PATH` {
		t.Fatalf("expected round-tripped ExecError, got err=%v rec=%+v", err, loaded)
	}

	ver, err := svc.VerifyReceipt(ctx, ws, rec.ID, *spec)
	if err != nil || ver.OK || !strings.Contains(ver.Reason, "not found") || strings.Contains(ver.Reason, "expected 0, got -1") {
		t.Fatalf("expected VerifyReceipt to surface ExecError without exit-code mismatch noise, got err=%v ver=%+v", err, ver)
	}

	adv, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
		WorkspaceRoot:  ws,
		WorkItemID:     detail.ID,
		NodeID:         "n1",
		ExecutionToken: claim.ExecutionToken,
		Status:         "pass",
		ReceiptID:      rec.ID,
	})
	if err != nil {
		t.Fatalf("SubmitNodeResult failed: %v", err)
	}
	if adv.Decision != DecisionBlocked || adv.Node.Status != NodeBlocked || adv.Node.RetryCount != 0 {
		t.Fatalf("expected immediate DecisionBlocked with 0 retries consumed, got %+v", adv)
	}
	if !strings.Contains(adv.Reason, "not found") {
		t.Fatalf("expected SubmitNodeResult reason to include not found detail, got %q", adv.Reason)
	}
}

func TestBlueprintQualityPhases(t *testing.T) {
	for _, name := range []string{"single", "feature", "bugfix", "refactor"} {
		nodes, edges, err := NewService().expandBlueprint(name, "scope", true)
		if err != nil || ValidateGraph(nodes, edges) != nil {
			t.Fatal(name, err)
		}
		if name == "single" {
			if len(nodes) != 1 {
				t.Fatal(nodes)
			}
			continue
		}
		if len(nodes) < 4 || nodes[2].NodeKind != NodeKindVerify || nodes[3].NodeKind != NodeKindReview || nodes[3].CanEditFiles {
			t.Fatal(name, nodes)
		}
	}
}

func TestCustomMergeRequiresNonWorktreeIsolation(t *testing.T) {
	svc := NewService()
	defer svc.Close()
	in := CreateWorkItemInput{WorkspaceRoot: t.TempDir(), Title: "Custom merge", Nodes: []TaskNode{
		{ID: "write"}, {ID: "combine", NodeKind: "merge"},
	}}
	for _, mode := range []IsolationMode{"", IsolationWorktree} {
		in.IsolationMode = mode
		_, err := svc.CreateWorkItem(t.Context(), in)
		for _, want := range []string{"combine", "worktree", "integrate (merge_gate)", "cannot commit"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("mode %q expected %q in %v", mode, want, err)
			}
		}
	}
	in.IsolationMode = IsolationDirect
	if _, err := svc.CreateWorkItem(t.Context(), in); err != nil {
		t.Fatal(err)
	}
}

func TestReopenBlockedRequiresCompleteAncestors(t *testing.T) {
	d := WorkItemDetail{Nodes: []TaskNode{{ID: "a", Status: NodeActive}, {ID: "b", Status: NodeDone}, {ID: "c", Status: NodeBlocked}},
		Edges: []TaskEdge{{FromNodeID: "a", ToNodeID: "b"}, {FromNodeID: "b", ToNodeID: "c"}}}
	if got := claimableNodes(d, true); len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("premature claim: %+v", got)
	}
	d.Nodes[0].Status = NodeDone
	if got := claimableNodes(d, true); len(got) != 1 || got[0].ID != "c" {
		t.Fatalf("expected c: %+v", got)
	}
}

func TestReopenBlockedThroughIntegration(t *testing.T) {
	ctx, ws := t.Context(), t.TempDir()
	svc := NewService()
	defer svc.Close()
	item, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{WorkspaceRoot: ws, Title: "Recover", Nodes: []TaskNode{
		{ID: "check", VerifySpec: &VerifyCommandSpec{Command: "true"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	gate, err := svc.EnsureIntegrationNode(ctx, ws, item.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	checkDone := func(want bool) {
		t.Helper()
		res, err := svc.EvaluateDoneGate(ctx, ws, item.ID)
		if err != nil || res.OK != want {
			t.Fatalf("DoneGate = %+v, %v", res, err)
		}
	}
	first, err := svc.ClaimNode(ctx, ws, item.ID, "check")
	if err != nil || first == nil {
		t.Fatalf("initial claim: %v", err)
	}
	sub := SubmitNodeResultInput{WorkspaceRoot: ws, WorkItemID: item.ID, NodeID: "check", ExecutionToken: first.ExecutionToken, Status: "needs-input"}
	if res, err := svc.SubmitNodeResult(ctx, sub); err != nil || res.Node.Status != NodeBlocked {
		t.Fatalf("block: %+v %v", res, err)
	}
	if got, err := svc.ClaimNode(ctx, ws, item.ID, "check"); err != nil || got != nil {
		t.Fatalf("default claim: %+v %v", got, err)
	}
	sub.Status = "pass"
	reopen := func(nodeID string) {
		t.Helper()
		claim, err := svc.ClaimNodeWithInput(ctx, ClaimNodeInput{WorkspaceRoot: ws, WorkItemID: item.ID, NodeID: nodeID, ReopenBlocked: true})
		if err != nil || claim == nil || claim.Node.ID != "check" || claim.ExecutionToken == "" || claim.ExecutionToken == sub.ExecutionToken {
			t.Fatalf("reopen: %+v %v", claim, err)
		}
		got, err := svc.GetWorkItem(ctx, ws, item.ID)
		if err != nil || got == nil || got.Status != WorkActive || got.Nodes[0].Status != NodeActive {
			t.Fatalf("persisted state: %+v %v", got, err)
		}
		if _, err := svc.SubmitNodeResult(ctx, sub); err == nil {
			t.Fatal("accepted stale token")
		}
		sub.ExecutionToken = claim.ExecutionToken
		checkDone(false)
	}
	reopen("check")
	if res, err := svc.SubmitNodeResult(ctx, sub); err != nil || res.Decision != DecisionBlocked {
		t.Fatalf("missing receipt: %+v %v", res, err)
	}
	reopen("")
	rec, err := svc.RecordReceipt(ctx, ws, ExecutionReceipt{WorkItemID: item.ID, NodeID: "check", Command: "true", Cwd: ws})
	if err != nil {
		t.Fatal(err)
	}
	sub.ReceiptID = rec.ID
	if res, err := svc.SubmitNodeResult(ctx, sub); err != nil || len(res.NextNodeIDs) != 1 || res.NextNodeIDs[0] != gate {
		t.Fatalf("advance: %+v %v", res, err)
	}
	if _, err := svc.SubmitNodeResult(ctx, sub); err == nil {
		t.Fatal("accepted token twice")
	}
	checkDone(false)
	claim, err := svc.ClaimNode(ctx, ws, item.ID, gate)
	if err != nil || claim == nil || claim.Node.NodeKind != NodeKindMergeGate {
		t.Fatalf("integration claim: %+v %v", claim, err)
	}
	if _, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{WorkspaceRoot: ws, WorkItemID: item.ID, NodeID: gate, ExecutionToken: claim.ExecutionToken, Status: "pass"}); err != nil {
		t.Fatal(err)
	}
	checkDone(true)
}
