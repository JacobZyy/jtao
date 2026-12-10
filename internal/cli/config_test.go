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

func TestWorkspacePolicyConfig(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("JTAO_STATE_DIR", stateDir)
	path := filepath.Join(stateDir, "custom-config.json")
	t.Setenv("JTAO_CONFIG_PATH", path)
	workspace := t.TempDir()
	otherWorkspace := t.TempDir()
	config := func(workspace string, args ...string) (*bytes.Buffer, error) {
		var out bytes.Buffer
		cmd := NewRootCmd()
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"--workspace", workspace, "--json", "config"}, args...))
		return &out, cmd.Execute()
	}
	assertPolicy := func(workspace string, want scheduler.WorkspacePolicy, args ...string) {
		t.Helper()
		out, err := config(workspace, args...)
		if err != nil {
			t.Fatal(err)
		}
		var got scheduler.WorkspacePolicy
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("config %v returned %+v, want %+v", args, got, want)
		}
	}
	defaults := scheduler.WorkspacePolicy{IsolationMode: workflow.IsolationWorktree, DeliveryMode: workflow.DeliveryMergeAndPush}
	assertPolicy(workspace, defaults, "get")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("reading defaults should leave config absent, got %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"existingSetting":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	assertPolicy(workspace, scheduler.WorkspacePolicy{
		IsolationMode: workflow.IsolationReadOnly, DeliveryMode: workflow.DeliveryMergeAndPush,
	}, "set", "--isolation-mode", "readonly")
	assertPolicy(otherWorkspace, defaults, "get")
	assertPolicy(otherWorkspace, scheduler.WorkspacePolicy{
		IsolationMode: workflow.IsolationWorktree, DeliveryMode: workflow.DeliveryLocalOnly,
	}, "set", "--delivery-mode", "local_only")
	if _, err := config(workspace, "concurrency", "--global", "4", "--per-workspace", "1"); err != nil {
		t.Fatal(err)
	}
	updated := scheduler.WorkspacePolicy{IsolationMode: workflow.IsolationReadOnly, DeliveryMode: workflow.DeliveryReportOnly}
	assertPolicy(workspace, updated, "set", "--delivery-mode", "report_only")
	assertPolicy(workspace, updated, "get")

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		ExistingSetting bool                                 `json:"existingSetting"`
		Policies        map[string]scheduler.WorkspacePolicy `json:"workspacePolicies"`
		Concurrency     scheduler.ConcurrencyConfig          `json:"concurrency"`
	}
	if err := json.Unmarshal(before, &saved); err != nil {
		t.Fatal(err)
	}
	if !saved.ExistingSetting || saved.Policies[otherWorkspace].DeliveryMode != workflow.DeliveryLocalOnly {
		t.Fatalf("writing one workspace policy changed other settings: %s", before)
	}
	if saved.Concurrency.MaxConcurrentRuns != 4 || saved.Concurrency.MaxConcurrentPerWorkspace != 1 {
		t.Fatalf("writing workspace policy changed concurrency settings: %+v", saved.Concurrency)
	}
	if _, err := config(workspace, "set", "--delivery-mode", "unknown"); err == nil {
		t.Fatal("unsupported delivery mode was accepted")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("invalid mode changed config")
	}
}
