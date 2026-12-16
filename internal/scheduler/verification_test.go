package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/verifyenv"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func proposal(command string, args []string, key string) runner.RunTurnResult {
	return runner.RunTurnResult{ParsedJSON: map[string]any{
		"diagnosis": "repair the invocation", "command": command, "args": args, "addEnv": key,
	}}
}

func TestCommandRepairRejectsWeakenedOrMalformedProposals(t *testing.T) {
	allowed := workflow.VerifyCommandSpec{Command: "mvn", Args: []string{"test", "-Dtest=A,B", "-pl", "core"}}
	for _, args := range [][]string{
		{"test", "-Dtest=A", "-pl", "core"}, {"test", "-pl", "core"}, {"test", "-Dtest=A,B"},
		{"test", "-Dtest=A,B", "-pl", "other"}, {"test", "-Dtest=A,B", "-pl", "core", "-DskipTests"},
		{"test", "-Dtest=A,B", "-pl", "core", "-Dmaven.test.skip=true"},
		{"test", "-Dtest=A,B", "-pl", "core", "--no-verify"},
		{"test", "-Dtest=A,B", "-pl", "core", "||", "true"},
		{"test", "-Dtest=A,B", "-pl", "core", "-Dtest=A"},
		{"test", "-Dtest=A,B", "-pl", "core; echo ok"},
	} {
		if matchesRepair(proposal("mvn", args, "").ParsedJSON, allowed, "") {
			t.Errorf("accepted %q", args)
		}
	}
	for _, cmd := range []string{"true", "/bin/true", "echo", "printf", "sh", "/tmp/mvn", "env", "mvn test", ""} {
		if matchesRepair(proposal(cmd, allowed.Args, "").ParsedJSON, allowed, "") {
			t.Errorf("accepted %s", cmd)
		}
	}
	goTest := workflow.VerifyCommandSpec{Command: "go", Args: []string{"test", "-race", "-run", "TestA|TestB", "./..."}}
	for _, args := range [][]string{
		{"test", "-race", "-run", "TestA", "./..."}, {"test", "-race", "./..."},
		{"test", "-race", "-run", "TestA|TestB", "./pkg"}, {"test", "-run", "TestA|TestB", "./..."},
		{"test", "-race", "-run", "TestA|TestB", "./...", "-skip", "TestB"},
	} {
		if matchesRepair(proposal("go", args, "").ParsedJSON, goTest, "") {
			t.Errorf("accepted %q", args)
		}
	}
	for _, mutation := range []func(map[string]any){
		func(m map[string]any) { m["addEnv"] = "GOFLAGS" },
		func(m map[string]any) { m["env"] = map[string]string{"PATH": "/tmp"} },
		func(m map[string]any) { m["expectedExitCode"] = 1 },
		func(m map[string]any) { m["receiptId"] = "receipt:claimed" },
		func(m map[string]any) { m["cwdRel"] = ".." },
		func(m map[string]any) { m["args"] = []any{"test", "-Dtest=A,B", "-pl", nil} },
		func(m map[string]any) { m["args"] = "test -Dtest=A,B -pl core" },
		func(m map[string]any) { m["diagnosis"] = "  " },
	} {
		m := proposal(allowed.Command, allowed.Args, "").ParsedJSON
		mutation(m)
		if matchesRepair(m, allowed, "") {
			t.Errorf("accepted %+v", m)
		}
	}
	valid := proposal(allowed.Command, allowed.Args, "").ParsedJSON
	valid["args"] = []any{"test", "-Dtest=A,B", "-pl", "core"}
	if !matchesRepair(valid, allowed, "") || !json.Valid(repairSchema) {
		t.Fatal("rejected valid structured response")
	}
}

func verificationItem(t *testing.T, ws string, spec workflow.VerifyCommandSpec, precheck bool) (*workflow.SQLiteService, string) {
	t.Helper()
	wf := workflow.NewService()
	t.Cleanup(func() { _ = wf.Close() })
	node := workflow.TaskNode{ID: "verify", Title: "check", CanEditFiles: !precheck, VerifySpec: &spec, MaxRetries: 2}
	if precheck {
		node.NodeKind = workflow.NodeKindVerify
	}
	item, err := wf.CreateWorkItem(t.Context(), workflow.CreateWorkItemInput{WorkspaceRoot: ws, Title: "verify", Nodes: []workflow.TaskNode{node}})
	if err != nil {
		t.Fatal(err)
	}
	return wf, item.ID
}

func verifiedNode(t *testing.T, wf *workflow.SQLiteService, ws, id string) workflow.TaskNode {
	t.Helper()
	item, err := wf.GetWorkItem(t.Context(), ws, id)
	if err != nil || item == nil || len(item.Nodes) != 1 {
		t.Fatalf("read node: %+v, %v", item, err)
	}
	return item.Nodes[0]
}

func checkRepairedNode(t *testing.T, wf *workflow.SQLiteService, ws, id string, kind verifyenv.FailureKind) {
	t.Helper()
	node := verifiedNode(t, wf, ws, id)
	if node.Status != workflow.NodeDone || node.RetryCount != 0 || len(node.EvidenceRefs) != 2 || node.Handoff == nil {
		t.Fatalf("node = %+v", node)
	}
	audit := strings.Join(node.Handoff.Findings, "\n")
	if !strings.Contains(audit, string(kind)) || !strings.Contains(audit, "\n- ") || !strings.Contains(audit, "\n+ ") || strings.Contains(audit, "do-not-leak") {
		t.Fatalf("incomplete or unsafe audit: %q", audit)
	}
	for i, ref := range node.EvidenceRefs {
		r, err := wf.GetReceipt(t.Context(), ws, ref)
		if err != nil || r == nil || r.NodeID != node.ID || r.WorkItemID != id || r.RunID == "" || r.StdoutSHA256 == "" ||
			!strings.Contains(audit, ref) || !slices.Contains(node.Handoff.EvidenceRefs, ref) {
			t.Fatalf("evidence %q: %+v, %v", ref, r, err)
		}
		if i == 0 {
			sealed, err := wf.VerifyReceipt(t.Context(), ws, ref, *node.VerifySpec)
			if err != nil || !sealed.OK {
				t.Fatalf("healed receipt not sealed: %+v, %v", sealed, err)
			}
		} else if r.FailureKind != kind || r.ExitCode == 0 {
			t.Fatalf("missing failed receipt: %+v", r)
		}
	}
}

func TestSoloPrecheckRepairsGlobUsingRealHostArgv(t *testing.T) {
	if _, err := exec.LookPath("zsh"); err != nil {
		t.Skip("requires zsh")
	}
	ws := t.TempDir()
	writeSoloFile(t, ws, "expected", "a\n")
	// Bracket expressions are also subject to zsh NOMATCH.
	wf, id := verificationItem(t, ws, workflow.VerifyCommandSpec{Command: "zsh", Args: []string{"-c", "grep -qx [ab] expected"}}, true)
	calls := 0
	res, err := (&SoloService{Workflow: wf}).Run(t.Context(), SoloRunInput{WorkspaceRoot: ws, WorkItemID: id, MaxIterations: 1,
		RunnerOverride: stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			calls++
			if in.SandboxMode != "read-only" || !strings.Contains(in.UserPrompt, "no matches found") || !slices.Equal(in.OutputSchema, repairSchema) {
				t.Fatalf("unexpected business turn: %s", in.UserPrompt)
			}
			return proposal("grep", []string{"-qx", "[ab]", "expected"}, ""), nil
		}},
	})
	if err != nil || calls != 1 || res.Turns != 0 || res.Run.Status != "done" {
		t.Fatalf("result %+v, %v, calls %d", res, err, calls)
	}
	checkRepairedNode(t, wf, ws, id, verifyenv.ShellGlob)
}

func TestSoloIntermediateRepairsMissingCommand(t *testing.T) {
	ws := t.TempDir()
	if err := os.Mkdir(filepath.Join(ws, "module"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeSoloFile(t, ws, "module/ready", "ok\n")
	grep, err := exec.LookPath("grep")
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-qx", "ok", "ready"}
	wf, id := verificationItem(t, ws, workflow.VerifyCommandSpec{Command: filepath.Join(ws, "obsolete", "grep"), Args: args, CwdRel: "module"}, false)
	calls := 0
	res, err := (&SoloService{Workflow: wf}).Run(t.Context(), SoloRunInput{WorkspaceRoot: ws, WorkItemID: id, MaxIterations: 1,
		RunnerOverride: stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			calls++
			if calls == 1 {
				return soloSuccess("ready")
			}
			if in.SandboxMode != "read-only" || !strings.Contains(in.UserPrompt, "command-not-found") || in.ExecutionCwd != filepath.Join(ws, "module") {
				t.Fatalf("wrong diagnostic turn: %s", in.UserPrompt)
			}
			return proposal(grep, args, ""), nil
		}},
	})
	if err != nil || calls != 2 || res.Turns != 1 || res.Run.Status != "done" {
		t.Fatalf("result %+v, %v, calls %d", res, err, calls)
	}
	checkRepairedNode(t, wf, ws, id, verifyenv.MissingCommand)
}

func TestTeamRepairsMissingEnvWithoutAcceptingModelValues(t *testing.T) {
	ws := t.TempDir()
	bin := filepath.Join(ws, "jdk", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "javac"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("JAVA_HOME", "")
	args := []string{"-c", `if [ -z "$JAVA_HOME" ]; then echo "JAVA_HOME is not set"; echo "$CI_TOKEN"; exit 1; fi; test -x "$JAVA_HOME/bin/javac" && test -n "$CI_TOKEN"`}
	wf, id := verificationItem(t, ws, workflow.VerifyCommandSpec{Command: "sh", Args: args, Env: map[string]string{"CI_TOKEN": "do-not-leak"}}, false)
	res, err := (&TeamService{Workflow: wf}).Run(t.Context(), TeamRunInput{WorkspaceRoot: ws, WorkItemID: id,
		RunnerOverride: stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			if strings.Contains(in.UserPrompt, "do-not-leak") {
				t.Error("verification secret leaked")
			}
			if in.SandboxMode == "read-only" {
				if !strings.Contains(in.UserPrompt, "JAVA_HOME is not set") {
					t.Error("missing diagnostic")
				}
				return proposal("sh", args, "JAVA_HOME"), nil
			}
			return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "ready"}}, nil
		}},
	})
	if err != nil || !res.OK {
		t.Fatalf("team result: %+v, %v", res, err)
	}
	checkRepairedNode(t, wf, ws, id, verifyenv.MissingEnv)
	items, err := wf.ListWorkItems(t.Context(), ws, []workflow.WorkItemStatus{workflow.WorkActive}, 10)
	if err != nil || len(items) != 1 || !strings.Contains(items[0].Objective, "[env +JAVA_HOME]") ||
		strings.Contains(items[0].Objective, "do-not-leak") || strings.Contains(items[0].Objective, filepath.Dir(bin)) {
		t.Fatalf("expected only the added environment key in governance report: %+v, %v", items, err)
	}
}

func TestSoloOfflineRepairAndBusinessRetry(t *testing.T) {
	for _, tc := range []struct {
		name                                                   string
		first                                                  string
		rerun                                                  string
		reject                                                 bool
		wantBusiness, wantDiagnosis, wantRetries, wantReceipts int
		wantStatus                                             string
	}{
		{"offline", "Cannot access central in offline mode", "", false, 1, 1, 0, 2, "done"},
		{"compilation", "Cannot access central in offline mode", "file.go:12: undefined: X", false, 2, 1, 1, 3, "done"},
		{"assertion-first", "--- FAIL: TestExample\nCannot access central in offline mode", "", false, 2, 0, 1, 2, "done"},
		{"compiler-first", "[ERROR] COMPILATION ERROR\nCannot access central in offline mode", "", false, 2, 0, 1, 2, "done"},
		{"second-command-error", "Cannot access central in offline mode", "JAVA_HOME is not set", false, 1, 1, 0, 2, "blocked"},
		{"invalid-proposal", "Cannot access central in offline mode", "", true, 1, 1, 0, 1, "blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			const cmd = "./mvnw"
			args := []string{"-q", "-o", "test", "-Dtest=Foo,Bar"}
			script := `#!/bin/sh
echo "$*" >> calls
if [ -f fixed ]; then exit 0; fi
if [ "$2" = "-o" ]; then echo "$FIRST" >&2; exit 1; fi
if [ -n "$RERUN" ]; then echo "$RERUN" >&2; exit 1; fi
test "$*" = "-q test -Dtest=Foo,Bar"
`
			if err := os.WriteFile(filepath.Join(ws, cmd), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			wf, id := verificationItem(t, ws, workflow.VerifyCommandSpec{Command: cmd, Args: args, Env: map[string]string{"FIRST": tc.first, "RERUN": tc.rerun}}, false)
			business, diagnoses := 0, 0
			res, err := (&SoloService{Workflow: wf}).Run(t.Context(), SoloRunInput{
				WorkspaceRoot: ws, WorkItemID: id, MaxIterations: 2,
				RunnerOverride: stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
					if in.SandboxMode == "read-only" {
						diagnoses++
						if tc.reject {
							return proposal(cmd, []string{"-q", "test", "-Dtest=Foo", "-DskipTests"}, ""), nil
						}
						return proposal(cmd, []string{"-q", "test", "-Dtest=Foo,Bar"}, ""), nil
					}
					business++
					if business == 2 {
						want := tc.first
						if tc.rerun != "" {
							want = tc.rerun
						}
						if !strings.Contains(in.UserPrompt, want) {
							t.Errorf("lost real error: %s", in.UserPrompt)
						}
						writeSoloFile(t, ws, "fixed", "ok")
					}
					return soloSuccess("ready")
				}},
			})
			node := verifiedNode(t, wf, ws, id)
			if err != nil || business != tc.wantBusiness || diagnoses != tc.wantDiagnosis || res.Run.Status != tc.wantStatus ||
				node.RetryCount != tc.wantRetries || len(node.EvidenceRefs) != tc.wantReceipts {
				t.Fatalf("business %d diagnoses %d run %s node %+v, note %s, err %v", business, diagnoses, res.Run.Status, node, res.FinalNote, err)
			}
			calls, err := os.ReadFile(filepath.Join(ws, "calls"))
			if err != nil || strings.Count(string(calls), "\n") != tc.wantReceipts || strings.Contains(string(calls), "skipTests") {
				t.Fatalf("actual executions: %s (%v)", calls, err)
			}
			if tc.wantDiagnosis > 0 && !strings.Contains(strings.Join(node.Handoff.Findings, "\n"), "offline-dependency") {
				t.Fatalf("lost command audit: %+v", node.Handoff)
			}
			if tc.wantStatus == "blocked" && !slices.Equal(node.VerifySpec.Args, args) {
				t.Fatalf("failed repair changed the original contract: %+v", node.VerifySpec)
			}
			items, err := wf.ListWorkItems(t.Context(), ws, nil, 10)
			wantItems := 1
			if tc.wantStatus == "done" && tc.wantDiagnosis > 0 {
				wantItems++
			}
			if err != nil || len(items) != wantItems {
				t.Fatalf("expected %d items after %s, got %+v, %v", wantItems, tc.name, items, err)
			}
		})
	}
}

func TestRebaseRepairPublishesOriginalNodeOnlyAfterGate(t *testing.T) {
	ctx, ws := t.Context(), t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()
	grep, err := exec.LookPath("grep")
	if err != nil {
		t.Fatal(err)
	}
	writeSoloFile(t, ws, "ready", "ok\n")
	spec := &workflow.VerifyCommandSpec{Command: filepath.Join(ws, "obsolete", "grep"), Args: []string{"-qx", "ok", "ready"}}
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws, Title: "recheck", Nodes: []workflow.TaskNode{
			{ID: "original-check", Status: workflow.NodeDone, VerifySpec: spec},
			{ID: "gate", NodeKind: workflow.NodeKindMergeGate},
		},
		Edges: []workflow.TaskEdge{{FromNodeID: "original-check", ToNodeID: "gate"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := wf.ClaimNode(ctx, ws, item.ID, "gate")
	if err != nil || claim == nil {
		t.Fatalf("claim: %v", err)
	}
	verify := &hostVerification{
		workflow: wf, input: runner.ReceiptExecInput{WorkspaceRoot: ws, ExecutionCwd: ws, WorkItemID: item.ID, RunID: "rebase"},
		agent: stubAgentRunner{fn: func(context.Context, runner.RunTurnInput) (runner.RunTurnResult, error) {
			return proposal(grep, spec.Args, ""), nil
		}},
		acquireSlot: func(context.Context) (*ExecutionSlot, error) { return nil, nil },
	}
	svc := SoloService{Workflow: wf}
	ids, err := svc.verifySoloIntegration(ctx, verify, &claim.Node, true)
	if err != nil || len(ids) != 2 {
		t.Fatalf("recheck: %v, %v", ids, err)
	}
	if items, err := wf.ListWorkItems(ctx, ws, nil, 10); err != nil || len(items) != 1 {
		t.Fatalf("premature follow-up: %+v, %v", items, err)
	}
	adv, err := svc.finishHostIntegration(ctx, ws, claim, soloIntegrationResult{status: "pass", receiptIDs: ids}, verify.findings)
	if err != nil || adv.Decision != workflow.DecisionCompleted {
		t.Fatalf("gate: %+v, %v", adv, err)
	}
	detail, err := wf.GetWorkItem(ctx, ws, item.ID)
	if err != nil || detail.Nodes[0].VerifySpec.Command != spec.Command || detail.Nodes[0].Handoff != nil {
		t.Fatalf("recheck changed a sealed contract: %+v, %v", detail, err)
	}
	items, err := wf.ListWorkItems(ctx, ws, []workflow.WorkItemStatus{workflow.WorkActive}, 10)
	if err != nil || len(items) != 1 || !strings.Contains(items[0].Objective, "original-check") || !strings.Contains(items[0].Objective, ids[0]) {
		t.Fatalf("missing recheck governance: %+v, %v", items, err)
	}
}

func TestTeamAutomaticNodesStillRequireHostReceipts(t *testing.T) {
	ws := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()
	spec := &workflow.VerifyCommandSpec{Command: "test", Args: []string{"-f", "ready"}}
	item, err := wf.CreateWorkItem(t.Context(), workflow.CreateWorkItemInput{
		WorkspaceRoot: ws, Title: "automatic gates", Nodes: []workflow.TaskNode{
			{ID: "edit", Role: "implementer", CanEditFiles: true},
			{ID: "review", Role: "reviewer", VerifySpec: spec},
			{ID: "gate", NodeKind: workflow.NodeKindMergeGate, VerifySpec: spec},
		},
		Edges: []workflow.TaskEdge{{FromNodeID: "edit", ToNodeID: "review"}, {FromNodeID: "review", ToNodeID: "gate"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeSoloFile(t, ws, "ready", "ok")
	res, err := (&TeamService{Workflow: wf}).Run(t.Context(), TeamRunInput{
		WorkspaceRoot: ws, WorkItemID: item.ID, RunnerOverride: stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			if !strings.Contains(in.UserPrompt, "`edit`") {
				t.Errorf("unexpected model call: %s", in.UserPrompt)
			}
			return runner.RunTurnResult{ParsedJSON: map[string]any{"status": "pass", "summary": "no changes"}}, nil
		}},
	})
	if err != nil || !res.OK || len(res.NodeRuns) != 3 || !res.NodeRuns[1].AutoCompleted || res.NodeRuns[2].MergeGate == nil {
		t.Fatalf("automatic team gates: %+v, %v", res, err)
	}
	for _, nr := range res.NodeRuns[1:] {
		if len(nr.ReceiptIDs) != 1 {
			t.Fatalf("missing proof for %+v", nr)
		}
		seal, err := wf.VerifyReceipt(t.Context(), ws, nr.ReceiptIDs[0], *spec)
		if err != nil || !seal.OK || seal.Receipt.NodeID != nr.NodeID {
			t.Fatalf("invalid gate receipt: %+v %v", seal, err)
		}
	}
}

func TestRebaseVerificationRejectsInvalidRepairWithoutBusinessRetry(t *testing.T) {
	ctx, ws := t.Context(), t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws, Title: "integration", Nodes: []workflow.TaskNode{
			{ID: "gate", NodeKind: workflow.NodeKindMergeGate},
			{ID: "test", VerifySpec: &workflow.VerifyCommandSpec{Command: filepath.Join(ws, "obsolete", "grep"), Args: []string{"-qx", "ok", "ready"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := wf.ClaimNode(ctx, ws, item.ID, "gate")
	if err != nil || claim == nil {
		t.Fatalf("claim: %v", err)
	}
	calls := 0
	verify := &hostVerification{
		workflow: wf, input: runner.ReceiptExecInput{WorkspaceRoot: ws, ExecutionCwd: ws, WorkItemID: item.ID, RunID: "run"},
		agent: stubAgentRunner{fn: func(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
			calls++
			return proposal("true", []string{}, ""), nil
		}},
		acquireSlot: func(context.Context) (*ExecutionSlot, error) { return nil, nil },
	}
	svc := SoloService{Workflow: wf}
	ids, err := svc.verifySoloIntegration(ctx, verify, &claim.Node, true)
	if !errors.Is(err, errIntegrationEnvironment) || calls != 1 || len(ids) != 1 {
		t.Fatalf("rebase gate %v, %v, calls %d", ids, err, calls)
	}
	adv, err := svc.finishHostIntegration(ctx, ws, claim, soloIntegrationResult{status: "needs-input", reason: err.Error(), receiptIDs: ids}, verify.findings)
	if err != nil || adv.Decision != workflow.DecisionHumanGate || adv.Node.RetryCount != 0 || len(adv.Node.EvidenceRefs) != 1 {
		t.Fatalf("unexpected advance %+v, %v", adv, err)
	}
}

func TestSoloBaselineFailuresPassFinalVerify(t *testing.T) {
	ws := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()
	const failure = `{"Action":"fail","Package":"pkg","Test":"TestOld"}`
	spec := workflow.VerifyCommandSpec{Command: "sh", Args: []string{"-c", `echo '` + failure + `'; exit 1`}}
	ctx := t.Context()
	base, err := wf.RecordReceipt(ctx, ws, workflow.ExecutionReceipt{Command: spec.Command, Args: spec.Args, Cwd: ws, ExitCode: 1, OutputExcerpt: failure, EnvSHA256: verifyenv.Digest(nil)})
	if err != nil {
		t.Fatal(err)
	}
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: ws, Title: "verify", BaselineReceiptID: base.ID, BaselineSpec: &spec, Nodes: []workflow.TaskNode{{NodeKind: workflow.NodeKindVerify, ID: "verify", Title: "check", VerifySpec: &spec}}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := (&SoloService{Workflow: wf}).Run(ctx, SoloRunInput{WorkspaceRoot: ws, WorkItemID: item.ID, MaxIterations: 1, RunnerOverride: stubAgentRunner{fn: func(context.Context, runner.RunTurnInput) (runner.RunTurnResult, error) {
		t.Fatal("unexpected agent turn")
		return runner.RunTurnResult{}, nil
	}}})
	if err != nil || result.Run.Status != "done" {
		t.Fatal(result, err)
	}
	node := verifiedNode(t, wf, ws, item.ID)
	if node.RetryCount != 0 || node.Handoff == nil || !strings.Contains(node.Handoff.Summary, "TestOld") {
		t.Fatal(node)
	}
}
