package deploy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("JTAO_CONFIG_PATH", "")
	t.Setenv("JTAO_STATE_DIR", filepath.Join(home, "state"))
	return home
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func save(t *testing.T, targets ...DeployTargetConfig) {
	t.Helper()
	if err := SaveTargets(targets); err != nil {
		t.Fatal(err)
	}
}

func TestTargetsRoundTripAndPreserveFieldsByID(t *testing.T) {
	home := isolate(t)
	t.Setenv("JTAO_STATE_DIR", "")
	dir := filepath.Join(home, ".jtao")
	if got, err := LoadTargets(); err != nil || len(got) != 0 {
		t.Fatalf("missing config: %v, %v", got, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("read created state: %v", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	writeFile(t, path, `{
		"unrelated":{"keep":9007199254740993},
		"deployTargets":[
			{"id":"one","kind":"app","workspacePath":"~/source","future":true,
			 "detect":{"strategy":"symlink_commit_dir","path":"~/current","future":1},
			 "actions":{"restartMode":"manual_app","installCommand":"make","future":2}},
			{"id":"remove","kind":"service","workspacePath":"~/other",
			 "detect":{"strategy":"command","command":"git rev-parse HEAD"}}
		]
	}`)
	got, err := LoadTargets()
	if err != nil || len(got) != 2 || got[0].Detect.Path != "~/current" {
		t.Fatalf("loaded %+v, %v", got, err)
	}
	one := got[0]
	one.Label = "First"
	one.Actions.InstallCommand = ""
	want := []DeployTargetConfig{{
		ID: "two", Kind: "binary", WorkspacePath: "~/other",
		Detect:  DetectConfig{Strategy: StrategySymlink, Path: "bin/tool", ProcessMatch: "tool"},
		Actions: ActionsConfig{InstallCommand: "make", RestartMode: RestartCommand, RestartCommand: "run", TimeoutSec: 20},
	}, one}
	save(t, want...)
	if got, err := LoadTargets(); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip %+v, %v", got, err)
	}
	var doc struct {
		Unrelated     struct{ Keep int64 }
		DeployTargets []struct {
			Future          bool
			Detect, Actions struct{ Future int }
		}
	}
	if err := json.Unmarshal([]byte(readFile(t, path)), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Unrelated.Keep != 9007199254740993 || doc.DeployTargets[0].Future || !doc.DeployTargets[1].Future ||
		doc.DeployTargets[1].Detect.Future != 1 || doc.DeployTargets[1].Actions.Future != 2 {
		t.Fatalf("lost unknown config: %+v", doc)
	}
	if state, err := statePath(); err != nil || state != filepath.Join(dir, "deploy-state.json") {
		t.Fatalf("state path = %s, %v", state, err)
	}
}

func TestTargetValidationLeavesOriginalFileIntact(t *testing.T) {
	home := isolate(t)
	path := filepath.Join(home, "custom.json")
	t.Setenv("JTAO_CONFIG_PATH", path)
	valid := DeployTargetConfig{ID: "demo", Kind: "service", WorkspacePath: home,
		Detect: DetectConfig{Strategy: StrategyCommand, Command: "git rev-parse HEAD"}}
	save(t, valid)
	original := readFile(t, path)
	if err := SaveTargets([]DeployTargetConfig{valid, valid}); err == nil {
		t.Fatal("duplicate ID accepted")
	}
	for _, change := range []func(*DeployTargetConfig){
		func(c *DeployTargetConfig) { c.ID = "" },
		func(c *DeployTargetConfig) { c.WorkspacePath = "" },
		func(c *DeployTargetConfig) { c.Kind = "other" },
		func(c *DeployTargetConfig) { c.Detect.Strategy = "other" },
		func(c *DeployTargetConfig) { c.Detect.Strategy = StrategySymlink },
		func(c *DeployTargetConfig) { c.Detect.Command = "" },
		func(c *DeployTargetConfig) { c.Actions.RestartMode = RestartCommand },
		func(c *DeployTargetConfig) { c.Actions.RestartMode = "other" },
		func(c *DeployTargetConfig) { c.Actions.TimeoutSec = -1 },
	} {
		invalid := valid
		change(&invalid)
		if err := SaveTargets([]DeployTargetConfig{invalid}); err == nil {
			t.Errorf("accepted %+v", invalid)
		}
	}
	if readFile(t, path) != original {
		t.Fatal("invalid settings overwrote config")
	}
	for _, broken := range []string{`{`, `{"deployTargets":{}}`, `{"deployTargets":[{"actions":true}]}`} {
		writeFile(t, path, broken)
		if _, err := LoadTargets(); err == nil {
			t.Errorf("loaded %s", broken)
		}
		if err := SaveTargets([]DeployTargetConfig{valid}); err == nil || readFile(t, path) != broken {
			t.Errorf("overwrote malformed config: %s", broken)
		}
	}
}
