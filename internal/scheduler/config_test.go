package scheduler

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/JacobZyy/jtao/internal/deploy"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestExecutionConfigLoadSave(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("JTAO_STATE_DIR", stateDir)
	t.Setenv("JTAO_CONFIG_PATH", "")
	path := filepath.Join(stateDir, "config.json")

	if cfg, err := LoadExecutionConfig(); err != nil || !reflect.DeepEqual(cfg, ExecutionConfig{}) {
		t.Fatalf("load missing execution config = %+v, %v", cfg, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("loading config created a file or returned an unexpected error: %v", err)
	}

	want := ExecutionConfig{
		NodeMaxOldSpaceMB:      1536,
		ChildEnv:               map[string]string{"DEMO_MODE": "one,two=three"},
		CodexDisableMcpServers: []string{"first", "second"},
	}
	if saved, err := SaveExecutionConfig(want); err != nil || !reflect.DeepEqual(saved, want) {
		t.Fatalf("save execution config = %+v, %v, want %+v", saved, err, want)
	}
	if loaded, err := LoadExecutionConfig(); err != nil || !reflect.DeepEqual(loaded, want) {
		t.Fatalf("reload execution config = %+v, %v, want %+v", loaded, err, want)
	}
}

func TestExecutionConfigSharesConfigFileWithOtherWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.json")
	t.Setenv("JTAO_CONFIG_PATH", path)
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	workspace := t.TempDir()
	seed := []byte(`{"unrelated":true,"execution":{"futureSetting":42}}`)
	if err := os.WriteFile(path, seed, 0o600); err != nil {
		t.Fatal(err)
	}

	writers := []func() error{
		func() error {
			return deploy.SaveTargets([]deploy.DeployTargetConfig{{
				ID: "sample", Kind: "binary", WorkspacePath: workspace,
				Detect: deploy.DetectConfig{Strategy: deploy.StrategySymlink, Path: "bin/tool"},
			}})
		},
		func() error {
			_, err := UpdateExecutionConfig(ExecutionConfigUpdate{NodeMaxOldSpaceMB: new(768)})
			return err
		},
		func() error {
			_, err := UpdateExecutionConfig(ExecutionConfigUpdate{
				ChildEnv:               &map[string]string{"DEMO_MODE": "on"},
				CodexDisableMcpServers: &[]string{"demo"},
			})
			return err
		},
		func() error {
			return UpdateConcurrencyConfig(ConcurrencyConfigUpdate{MaxConcurrentRuns: new(4)})
		},
		func() error {
			_, err := WriteWorkspacePolicy(workspace, WorkspacePolicy{DeliveryMode: workflow.DeliveryLocalOnly})
			return err
		},
	}
	start := make(chan struct{})
	results := make(chan error, len(writers))
	for _, write := range writers {
		go func() {
			<-start
			results <- write()
		}()
	}
	close(start)
	for range writers {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}

	want := ExecutionConfig{
		NodeMaxOldSpaceMB:      768,
		ChildEnv:               map[string]string{"DEMO_MODE": "on"},
		CodexDisableMcpServers: []string{"demo"},
	}
	if cfg, err := LoadExecutionConfig(); err != nil || !reflect.DeepEqual(cfg, want) {
		t.Fatalf("concurrent updates left execution config %+v, %v, want %+v", cfg, err, want)
	}
	if cfg := LoadConcurrencyConfig(); cfg.MaxConcurrentRuns != 4 {
		t.Fatalf("concurrent updates left concurrency config %+v", cfg)
	}
	if targets, err := deploy.LoadTargets(); err != nil || len(targets) != 1 || targets[0].ID != "sample" {
		t.Fatalf("concurrent updates left deploy targets %+v, %v", targets, err)
	}
	if policy, err := ReadWorkspacePolicy(workspace); err != nil || policy.DeliveryMode != workflow.DeliveryLocalOnly {
		t.Fatalf("concurrent updates left workspace policy %+v, %v", policy, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var preserved struct {
		Unrelated bool `json:"unrelated"`
		Execution struct {
			FutureSetting int `json:"futureSetting"`
		} `json:"execution"`
	}
	if err := json.Unmarshal(data, &preserved); err != nil {
		t.Fatal(err)
	}
	if !preserved.Unrelated || preserved.Execution.FutureSetting != 42 {
		t.Fatalf("config writers lost unrecognized fields: %s", data)
	}
}

func TestExecutionConfigRejectsInvalidSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("JTAO_CONFIG_PATH", path)
	original := []byte(`{"execution":{"nodeMaxOldSpaceMB":512}}`)
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []ExecutionConfig{
		{NodeMaxOldSpaceMB: -1},
		{ChildEnv: map[string]string{"INVALID=KEY": "value"}},
		{ChildEnv: map[string]string{"KEY": "value\x00"}},
	} {
		if _, err := SaveExecutionConfig(cfg); err == nil {
			t.Errorf("saved invalid execution config %+v", cfg)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, original) {
		t.Fatalf("a rejected change modified the config: %s", data)
	}
	if err := os.WriteFile(path, []byte(`{"execution":{"childEnv":[]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadExecutionConfig(); err == nil {
		t.Fatal("loaded execution config with a malformed childEnv")
	}
}

func TestWorkspaceFinishActionPrimary(t *testing.T) {
	root := t.TempDir()
	t.Setenv("JTAO_CONFIG_PATH", filepath.Join(t.TempDir(), "config.json"))
	actions := []FinishActionConfig{{ID: "build", Kind: "command", Command: "make build"}}
	save := func() error {
		_, err := WriteWorkspaceSettings(root, WorkspaceSettings{FinishActions: actions})
		return err
	}
	if err := save(); err != nil {
		t.Fatal(err)
	}
	actions = append(actions, FinishActionConfig{ID: "pr", Kind: "open_pr", Primary: true})
	if err := save(); err != nil {
		t.Fatal(err)
	}
	actions[0].Primary = true
	if err := save(); err == nil {
		t.Fatal("accepted two primary finish actions")
	}
	got, err := ReadFinishActions(root)
	if err != nil || !IsPRMode(got) || got[0].Primary {
		t.Fatalf("invalid update changed primary action: %+v, %v", got, err)
	}
}
