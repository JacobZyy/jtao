package ui

import (
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
)

func TestFinishActionRequest(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("JTAO_CONFIG_PATH", config)
	if err := os.Mkdir(filepath.Join(root, ".jtao"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".jtao", "project.json"), []byte(`{"finishActions":[{"id":"build","kind":"command","command":"touch forbidden","previewCommand":"touch forbidden","localExecutable":true}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	h := new(Server).Handler()
	post := func(extra string, want int) {
		t.Helper()
		body := fmt.Sprintf(`{"workspacePath":%q,"actionId":"build"%s}`, root, extra)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/api/workspaces/finish-action", strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%d: %s", w.Code, w.Body.String())
		}
	}
	post("", 409)
	post(`,"mode":"preview"`, 409)
	if err := os.WriteFile(config, []byte(fmt.Sprintf(`{"workspacePolicies":{%q:{"finishActions":[{"id":"build","kind":"command","command":"touch allowed"}]}}}`, root)), 0600); err != nil {
		t.Fatal(err)
	}
	post(`,"mode":"preview"`, 409)
	post(`,"mode":"other"`, 400)
	post(`,"mode":null`, 400)
	post(`,"mode":""`, 400)
	post(`,"previewCommand":"touch forbidden"`, 400)
	post(`,"command":"touch forbidden"`, 400)
	if _, err := os.Stat(filepath.Join(root, "allowed")); !os.IsNotExist(err) {
		t.Fatal("unexpected execution")
	}
	post("", 200)
	if _, err := os.Stat(filepath.Join(root, "allowed")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "forbidden")); !os.IsNotExist(err) {
		t.Fatal("repository command executed")
	}
}

func TestIntegrationStructuredFields(t *testing.T) {
	wt := &runner.WorktreeHandle{IntegrationStatus: "conflict", ConflictFiles: []string{"real"}, PrimaryHeadAtBlock: "abc", IntegrationError: "primary worktree has uncommitted changes (wrong)"}
	got := buildWorkItemIntegration(wt, "", "main", false)
	if got.Status != "conflict" || got.PrimaryHeadAtBlock != "abc" || len(got.ConflictFiles) != 1 || got.ConflictFiles[0] != "real" {
		t.Fatalf("%+v", got)
	}
}

func TestSiblingOverlapPreview(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v", out, err)
		}
	}
	git("init", "-b", "main")
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "init")
	var items []WorkItemProgress
	for _, id := range []string{"a", "b", "c"} {
		path := filepath.Join(t.TempDir(), id)
		git("worktree", "add", "--detach", path)
		if err := os.WriteFile(filepath.Join(path, "shared"), []byte(id), 0600); err != nil {
			t.Fatal(err)
		}
		items = append(items, WorkItemProgress{ID: id, ProjectPath: root, WorktreePath: path, Archived: id == "c"})
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		snapshot := append([]WorkItemProgress(nil), items...)
		attachWorktreePreviews(snapshot)
		if len(snapshot[0].OverlapPeers) > 0 {
			for i, item := range snapshot[:2] {
				if len(item.OverlapPeers) != 1 || item.OverlapPeers[0].WorkItemID != items[1-i].ID || strings.Join(item.OverlapPeers[0].Files, ",") != "shared" || item.MergePreview == nil || item.MergePreview.Status != "clean" {
					t.Fatalf("unexpected preview %+v", item)
				}
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("missing sibling overlap")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestFinishActionModes(t *testing.T) {
	root := t.TempDir()
	t.Setenv("JTAO_CONFIG_PATH", filepath.Join(t.TempDir(), "config.json"))
	s := new(Server)
	const policy = "/api/config/workspace-policy"
	const action = "/api/workspaces/finish-action"
	prefix := fmt.Sprintf(`{"workspacePath":%q,`, root)
	deliveryRequest(t, s, policy, prefix+`"finishActions":[{"id":"build","kind":"command","primary":true,"command":"printf applied","previewCommand":"printf plan"},{"id":"fail","kind":"command","command":"printf '%70000s' x; printf problem >&2; exit 3"}]}`, 200, nil)
	var settings struct {
		FinishActions []struct{ PreviewCommand string }
	}
	deliveryRequest(t, s, policy+"?workspace="+url.QueryEscape(root), "", 200, &settings)
	if len(settings.FinishActions) != 2 || settings.FinishActions[0].PreviewCommand != "printf plan" {
		t.Fatalf("%+v", settings)
	}
	for _, tc := range []struct{ body, mode, output string }{
		{`"actionId":"build","mode":"preview"}`, "preview", "plan"},
		{`"actionId":"build","mode":"run"}`, "run", "applied"},
		{`"actionId":"build"}`, "run", "applied"},
	} {
		var got map[string]any
		deliveryRequest(t, s, action, prefix+tc.body, 200, &got)
		if got["actionId"] != "build" || got["mode"] != tc.mode || got["ok"] != true || got["output"] != tc.output {
			t.Fatalf("%+v", got)
		}
	}
	var failed map[string]any
	deliveryRequest(t, s, action, prefix+`"actionId":"fail"}`, 409, &failed)
	output, _ := failed["output"].(string)
	message, _ := failed["error"].(string)
	if failed["actionId"] != "fail" || failed["mode"] != "run" || failed["ok"] != false || message == "" || len(output) != 64<<10 || !strings.HasSuffix(output, "xproblem") {
		t.Fatalf("failure response error=%q output length=%d", message, len(output))
	}
}
