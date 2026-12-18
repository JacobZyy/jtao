package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkFinishTrust(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("JTAO_CONFIG_PATH", config)
	if err := os.Mkdir(filepath.Join(root, ".jtao"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".jtao", "project.json"), []byte(`{"finishActions":[{"id":"test","kind":"command","command":"touch forbidden"},{"id":"clean","kind":"prune_worktrees"},{"id":"push","kind":"git_push"},{"id":"install","kind":"deploy_target","targetId":"app"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		cmd := newWorkCmd(&App{Workspace: root, JSONOutput: true})
		cmd.SetArgs(append([]string{"finish"}, args...))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		err := cmd.Execute()
		return out.String(), err
	}
	out, err := run()
	if err != nil || strings.Contains(out, "forbidden") || strings.Count(out, `"localExecutable": true`) != 3 || !strings.Contains(out, `"localExecutable": false`) {
		t.Fatalf("%s %v", out, err)
	}
	if _, err = run("test"); err == nil {
		t.Fatal("trusted project command")
	}
	if err = os.WriteFile(config, []byte(fmt.Sprintf(`{"workspacePolicies":{%q:{"finishActions":[{"id":"test","kind":"command","command":"echo local-$JTAO_WORK_ITEM_ID","previewCommand":"echo plan-$JTAO_WORK_ITEM_ID"}]}}}`, root)), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err = run(); err != nil || !strings.Contains(out, `"hasPreview": true`) || strings.Contains(out, "echo") {
		t.Fatalf("%s %v", out, err)
	}
	if out, err = run("test", "--preview", "--work-item", "example"); err != nil || !strings.Contains(out, "plan-example") || !strings.Contains(out, `"mode": "preview"`) || strings.Contains(out, "local-example") {
		t.Fatalf("%s %v", out, err)
	}
	if out, err = run("test"); err != nil || !strings.Contains(out, "local") {
		t.Fatalf("%s %v", out, err)
	}
	if out, err = run("test", "--work-item", "example"); err != nil || !strings.Contains(out, "local-example") {
		t.Fatalf("%s %v", out, err)
	}
	if _, err = os.Stat(filepath.Join(root, "forbidden")); !os.IsNotExist(err) {
		t.Fatal("repository command executed")
	}
}
