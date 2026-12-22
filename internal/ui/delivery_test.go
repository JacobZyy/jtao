package ui

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func deliveryRequest(t *testing.T, s *Server, path, body string, want int, out any) {
	t.Helper()
	method := "POST"
	if body == "" {
		method = "GET"
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	if w.Code != want {
		t.Fatalf("%s %s returned %d: %s", method, path, w.Code, w.Body)
	}
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFinishActionPrimarySaves(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("JTAO_CONFIG_PATH", filepath.Join(t.TempDir(), "config.json"))
	s := new(Server)
	const path = "/api/config/workspace-policy"
	prefix := fmt.Sprintf(`{"workspacePath":%q,`, ws)
	const command = `{"id":"build","kind":"command","command":"make build"}`
	const pr = `{"id":"pr","kind":"open_pr","primary":true}`
	deliveryRequest(t, s, path, prefix+`"finishActions":[`+command+`]}`, 200, nil)
	deliveryRequest(t, s, path, prefix+`"deliveryMode":"local_only","finishActions":[`+command+`]}`, 200, nil)
	deliveryRequest(t, s, path, prefix+`"finishActions":[`+command+`,`+pr+`]}`, 200, nil)
	deliveryRequest(t, s, path, prefix+`"finishActions":[`+pr+`,{"id":"send","kind":"git_push","primary":true}]}`, 400, nil)
}

func TestDeliverySettings(t *testing.T) {
	ws := t.TempDir()
	t.Setenv("JTAO_CONFIG_PATH", filepath.Join(t.TempDir(), "config.json"))
	if err := os.Mkdir(filepath.Join(ws, ".jtao"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".jtao", "project.json"), []byte(`{"finishActions":[{"id":"send","kind":"git_push"},{"id":"review","kind":"open_pr","primary":true,"promptTemplate":"Review"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	s := new(Server)
	const path = "/api/config/workspace-policy"
	prefix := fmt.Sprintf(`{"workspacePath":%q,`, ws)
	deliveryRequest(t, s, path, prefix+`"finishActions":[{"id":"send","kind":"agent_handoff","unexpected":1}]}`, 400, nil)
	deliveryRequest(t, s, path, prefix+`"finishActions":[{"id":"send","kind":"agent_handoff","primary":true,"provider":"agent","promptTemplate":"Publish"}]}`, 200, nil)
	deliveryRequest(t, s, path, prefix+`"completionChecklist":["verify"]}`, 200, nil)
	var got scheduler.WorkspaceSettings
	deliveryRequest(t, s, path+"?workspace="+url.QueryEscape(ws), "", 200, &got)
	if len(got.FinishActions) != 1 || strings.Join(got.CompletionChecklist, ",") != "verify" {
		t.Fatalf("%+v", got)
	}
	actions, err := scheduler.ReadFinishActions(ws)
	if err != nil || len(actions) != 2 || actions[0].Kind != "agent_handoff" || !actions[0].Primary || actions[0].Provider != "agent" || actions[0].PromptTemplate != "Publish" || actions[0].LocalExecutable || actions[1].Primary || actions[1].Kind != "open_pr" || actions[1].LocalExecutable {
		t.Fatalf("%+v %v", actions, err)
	}
	deliveryRequest(t, s, "/api/workspaces/finish-action", prefix+`"actionId":"send","workItemId":"wi"}`, 409, nil)
	deliveryRequest(t, s, path, prefix+`"finishActions":[],"completionChecklist":[]}`, 200, nil)
	deliveryRequest(t, s, path+"?workspace="+url.QueryEscape(ws), "", 200, &got)
	if len(got.FinishActions)+len(got.CompletionChecklist) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestWorkspaceDeliveryPush(t *testing.T) {
	wf, ws, hash := setupOverviewIntegratedCommit(t, workflow.DeliveryMergeAndPush)
	ctx := t.Context()
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: ws, ID: "second", Title: "Second", Objective: "Share commit"}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, ws, "second", workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	db, err := wf.DB(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `INSERT INTO runs (id,work_item_id,mode,provider,status,worktree_json,created_at,updated_at)
 SELECT 'second-run','second',mode,provider,status,worktree_json,created_at,updated_at FROM runs WHERE work_item_id='wi-push-state'`); err != nil {
		t.Fatal(err)
	}
	if got := runner.BranchCommit(ws, "main"); got != hash {
		t.Fatalf("branch commit = %q, want %q", got, hash)
	}
	s := &Server{Workflow: wf, ResolveWorkspaces: func() ([]string, error) { return []string{ws}, nil }}
	read := func() DeliverySummary {
		var snap OverviewSnapshot
		deliveryRequest(t, s, "/api/overview", "", 200, &snap)
		return snap.Workspaces[0].DeliverySummary
	}
	const path = "/api/workspaces/push"
	deliveryRequest(t, s, path, fmt.Sprintf(`{"workspacePath":%q,"workItemId":"second"}`, ws), 400, nil)
	if got := read(); got.Branch != "main" || got.AheadCount != 1 || len(got.PendingWorkItemIDs) != 2 {
		t.Fatalf("before: %+v", got)
	}
	deliveryRequest(t, s, path, fmt.Sprintf(`{"workspacePath":%q}`, ws), 200, nil)
	if got := read(); got.AheadCount != 0 || len(got.PendingWorkItemIDs) != 0 {
		t.Fatalf("after: %+v", got)
	}
}
