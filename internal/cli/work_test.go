package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestWorkGraphAndReceiptEnv(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	t.Setenv("JTAO_FILTER", "inherited")
	ws := t.TempDir()
	graph := filepath.Join(ws, "graph.json")
	if err := os.WriteFile(graph, []byte(`{"nodes":[{"id":"check","verifySpec":{
		"command":"printenv","args":["JTAO_FILTER"],"env":{"JTAO_EMPTY":"","JTAO_FILTER":"src/*, x=?"},"expectedExitCode":0
	}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	app := &App{Workspace: ws, JSONOutput: true, Workflow: workflow.NewService()}
	defer app.Workflow.Close()
	var out bytes.Buffer
	run := func(args ...string) error {
		out.Reset()
		cmd := newWorkCmd(app)
		cmd.SetArgs(args)
		cmd.SetOut(&out)
		return cmd.ExecuteContext(t.Context())
	}
	if err := run("create", "--title", "check", "--graph", graph, "--export-md=false"); err != nil {
		t.Fatal(err)
	}
	claim := func(flags ...string) string {
		t.Helper()
		if err := run(append([]string{"claim", "--id", "check", "--node", "check"}, flags...)...); err != nil {
			t.Fatal(err)
		}
		var got workflow.ClaimedCommand
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.ExecutionToken == "" {
			t.Fatalf("claim: %s %v", out.Bytes(), err)
		}
		return got.ExecutionToken
	}
	first := claim()
	if err := run("submit", "--id", "check", "--node", "check", "--token", first, "--status", "needs-input", "--summary", "waiting"); err != nil {
		t.Fatal(err)
	}
	if err := run("claim", "--id", "check"); err == nil {
		t.Fatal("claimed blocked node by default")
	}
	token := claim("--reopen-blocked")
	if token == first {
		t.Fatal("reused token")
	}
	if err := run("receipt", "run", "--env", "missing-value", "--", "printenv", "JTAO_FILTER"); err == nil {
		t.Fatal("accepted --env without KEY=VALUE")
	}
	if err := run("receipt", "run", "--id", "check", "--node", "check", "--env", "JTAO_FILTER=old",
		"--env", "JTAO_FILTER=src/*, x=?", "--env", "JTAO_EMPTY=", "--", "printenv", "JTAO_FILTER"); err != nil {
		t.Fatal(err)
	}
	var rec runner.ReceiptExecOutput
	if err := json.Unmarshal(out.Bytes(), &rec); err != nil || rec.Record.OutputExcerpt != "src/*, x=?" {
		t.Fatalf("unexpected receipt %s, %v", out.Bytes(), err)
	}
	item, err := app.Workflow.GetWorkItem(t.Context(), ws, "check")
	if err != nil || item == nil || len(item.Nodes) != 1 || item.Nodes[0].VerifySpec == nil || len(item.Nodes[0].VerifySpec.Env) != 2 {
		t.Fatalf("missing persisted spec: %+v, %v", item, err)
	}
	if verified, err := app.Workflow.VerifyReceipt(t.Context(), ws, rec.ReceiptID, *item.Nodes[0].VerifySpec); err != nil || !verified.OK {
		t.Fatalf("receipt did not match graph: %+v, %v", verified, err)
	}
	if err := run("submit", "--id", "check", "--node", "check", "--token", token, "--receipt", rec.ReceiptID, "--summary", "verified"); err != nil {
		t.Fatal(err)
	}
	if gate, err := app.Workflow.EvaluateDoneGate(t.Context(), ws, "check"); err != nil || !gate.OK {
		t.Fatalf("DoneGate: %+v %v", gate, err)
	}
}

func TestWorkCreateOriginSession(t *testing.T) {
	originFlags := []string{"--origin-client", "codex", "--origin-session-id", "provider-id"}
	for _, tc := range []struct {
		name, threadID          string
		flags                   []string
		wantClient, wantSession string
	}{
		{"automatic", "thread-1", nil, "t3code", "thread-1"},
		{"thread overrides flags", " thread-1 ", originFlags, "t3code", "thread-1"},
		{"legacy flags", "", originFlags, "codex", "provider-id"},
		{"legacy default", "", nil, "cli", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("JTAO_STATE_DIR", t.TempDir())
			t.Setenv("T3CODE_THREAD_ID", tc.threadID)
			app := &App{Workspace: t.TempDir(), Workflow: workflow.NewService()}
			defer app.Workflow.Close()
			cmd := newWorkCmd(app)
			cmd.SetArgs(append([]string{"create", "--title", "origin", "--export-md=false"}, tc.flags...))
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			item, err := app.Workflow.GetWorkItem(t.Context(), app.Workspace, "origin")
			if err != nil || item == nil {
				t.Fatalf("load origin: item=%v err=%v", item, err)
			}
			if item.OriginClient != tc.wantClient || item.OriginSessionID != tc.wantSession {
				t.Fatalf("origin = %q/%q, want %q/%q", item.OriginClient, item.OriginSessionID, tc.wantClient, tc.wantSession)
			}
		})
	}
}

func TestWorkCreateDefaultsAndSoloPolicyOverrides(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	ws := t.TempDir()
	if _, err := scheduler.WriteWorkspacePolicy(ws, scheduler.WorkspacePolicy{
		IsolationMode: workflow.IsolationWorktree,
		DeliveryMode:  workflow.DeliveryLocalOnly,
	}); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	codex := `#!/bin/sh
case " $* " in
*' --sandbox read-only '*) ;;
*) exit 1 ;;
esac
printf '%s\n' '{"outcome":"success","summary":"checked","evidenceRefs":["file:README.md"],"selfReport":{"progressMade":true}}'
`
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(codex), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("# Workspace\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI := func(result any, args ...string) {
		t.Helper()
		var out bytes.Buffer
		cmd := NewRootCmd()
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"--workspace", ws, "--json"}, args...))
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(out.Bytes(), result); err != nil {
			t.Fatal(err)
		}
	}

	var item workflow.WorkItemDetail
	runCLI(&item, "work", "create", "--title", "Inspect", "--isolation-mode", "direct", "--export-md=false")
	if item.IsolationMode != workflow.IsolationDirect || item.DeliveryMode != workflow.DeliveryLocalOnly {
		t.Fatalf("unexpected work create policy: %+v", item.WorkItem)
	}
	var run scheduler.SoloRunResult
	runCLI(&run, "solo", "run", "--work-item", item.ID, "--isolation-mode", "readonly", "--delivery-mode", "report_only")
	if run.Run.Status != "done" || run.Run.Worktree != nil || run.WorkItem.IsolationMode != workflow.IsolationReadOnly ||
		run.WorkItem.DeliveryMode != workflow.DeliveryReportOnly {
		t.Fatalf("unexpected Solo result: %+v", run)
	}
}
