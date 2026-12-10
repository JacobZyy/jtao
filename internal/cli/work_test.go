package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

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
