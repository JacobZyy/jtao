package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestConcurrencyConfigMemoryGuard(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	run := func(args ...string) (string, error) {
		var output bytes.Buffer
		cmd := NewRootCmd()
		cmd.SetOut(&output)
		cmd.SetArgs(append([]string{"config", "concurrency"}, args...))
		err := cmd.Execute()
		return output.String(), err
	}
	if _, err := run("--memory-guard=false", "--min-free-pct", "0"); err != nil {
		t.Fatal(err)
	}
	output, err := run("--json")
	if err != nil {
		t.Fatal(err)
	}
	status := scheduler.ConcurrencyStatus{MemoryGuardEnabled: true, MinAvailableMemoryPct: 25}
	if err := json.Unmarshal([]byte(output), &status); err != nil {
		t.Fatal(err)
	}
	if status.MemoryGuardEnabled || status.MinAvailableMemoryPct != 0 || status.MemoryGuardTriggered {
		t.Fatalf("expected guard disabled and a threshold of 0, got %+v", status)
	}
	output, err = run()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "memory guard: enabled=false minAvailable=0% triggered=false") || !strings.Contains(output, "host memory:") {
		t.Fatalf("expected guard state and host memory in text output, got %q", output)
	}
}

func TestConcurrencyConfigVerifies(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	run := func(args ...string) (string, error) {
		var output bytes.Buffer
		cmd := NewRootCmd()
		cmd.SetOut(&output)
		cmd.SetArgs(append([]string{"config", "concurrency"}, args...))
		err := cmd.Execute()
		return output.String(), err
	}
	assertLimit := func(want int, args ...string) {
		t.Helper()
		output, err := run(append([]string{"--json"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		var status scheduler.ConcurrencyStatus
		if err := json.Unmarshal([]byte(output), &status); err != nil {
			t.Fatal(err)
		}
		if status.MaxConcurrentVerifies != want || status.ActiveVerifies != 0 || status.QueuedVerifies != 0 {
			t.Fatalf("expected verify limit %d with empty slots, got %+v", want, status)
		}
	}
	assertLimit(1)
	assertLimit(3, "--verifies", "3")
	assertLimit(3)
	assertLimit(0, "--verifies", "0")
	assertLimit(0, "--global", "4")
	if _, err := run("--verifies", "-1"); err == nil || !strings.Contains(err.Error(), "maxConcurrentVerifies") {
		t.Fatalf("expected validation error for negative verify limit, got %v", err)
	}
	output, err := run()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "verify slots: max=0 active=0 queued=0") {
		t.Fatalf("expected verify occupancy and persisted 0 limit in text output, got %q", output)
	}
}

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

func TestExecutionConfigCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("JTAO_CONFIG_PATH", path)
	run := func(args ...string) (string, error) {
		var output bytes.Buffer
		cmd := NewRootCmd()
		cmd.SetOut(&output)
		cmd.SetArgs(append([]string{"config", "execution"}, args...))
		err := cmd.Execute()
		return output.String(), err
	}
	assertConfig := func(want scheduler.ExecutionConfig, args ...string) {
		t.Helper()
		output, err := run(append(args, "--json")...)
		if err != nil {
			t.Fatal(err)
		}
		var cfg scheduler.ExecutionConfig
		if err := json.Unmarshal([]byte(output), &cfg); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(cfg, want) {
			t.Fatalf("execution %v returned %+v, want %+v", args, cfg, want)
		}
	}

	assertConfig(scheduler.ExecutionConfig{})
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("viewing the default execution config created a config file: %v", err)
	}
	config := scheduler.ExecutionConfig{
		NodeMaxOldSpaceMB:      1024,
		ChildEnv:               map[string]string{"TEST_MODE": "one,two=three", "EMPTY": ""},
		CodexDisableMcpServers: []string{"demo", "demo-two", "demo-three"},
	}
	assertConfig(config, "--node-max-old-space-mb", "1024", "--disable-mcp", "demo,demo-two",
		"--disable-mcp=demo-three", "--child-env", "TEST_MODE=one,two=three", "--child-env=EMPTY=")
	config.NodeMaxOldSpaceMB = 0
	assertConfig(config, "--node-max-old-space-mb=0")
	assertConfig(config)

	output, err := run()
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"nodeMaxOldSpaceMB=0", `codexDisableMcpServers=["demo" "demo-two" "demo-three"]`, `"TEST_MODE":"one,two=three"`} {
		if !strings.Contains(output, field) {
			t.Errorf("execution output %q is missing %q", output, field)
		}
	}

	for _, args := range [][]string{
		{"--node-max-old-space-mb=-1"},
		{"--node-max-old-space-mb=2048", "--child-env=missing-equals"},
		{"--child-env==missing-key"},
	} {
		if _, err := run(args...); err == nil {
			t.Errorf("execution accepted invalid flags %v", args)
		}
	}
	assertConfig(config)
	config.ChildEnv = map[string]string{}
	config.CodexDisableMcpServers = []string{}
	assertConfig(config, "--disable-mcp=", "--child-env=")
	assertConfig(config)
}
