package ui

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestForceRemoveEndpoint(t *testing.T) {
	root := t.TempDir()
	t.Setenv("JTAO_WORKTREE_ROOT", t.TempDir())
	t.Setenv("JTAO_STATE_DIR", "")
	for _, args := range [][]string{{"init", "-b", "main"}, {"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
	}
	ctx := t.Context()
	wf := workflow.NewService()
	defer wf.Close()
	item, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: root, Title: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, root, item.ID, workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	h, err := (runner.WorktreeManager{}).Prepare(root, "solo", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(h)
	db, _ := wf.DB(ctx, root)
	if _, err := db.Exec(`INSERT INTO runs(id,work_item_id,mode,status,worktree_json,created_at,updated_at) VALUES('solo',?,'solo','done',?,'','')`, item.ID, string(raw)); err != nil {
		t.Fatal(err)
	}
	s := &Server{Workflow: wf, ResolveWorkspaces: func() ([]string, error) { return []string{root}, nil }}
	handler := s.Handler()
	call := func(method, body, origin, remote string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, "http://localhost/api/worktrees/force-remove", strings.NewReader(body))
		r.Header.Set("Origin", origin)
		r.RemoteAddr = remote + ":9000"
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Fatal(rec.Code, rec.Body.String())
		}
		if want == 409 {
			var refusal struct{ Code, Error string }
			if json.Unmarshal(rec.Body.Bytes(), &refusal) != nil || refusal.Code == "" || refusal.Error == "" {
				t.Fatal(rec.Body.String())
			}
		}
		return rec.Body.String()
	}
	const local = "127.0.0.1"
	call("GET", "", "", local, 405)
	for _, body := range []string{"null", "{", "{} {}", `{"canForceRemove":true}`, strings.Repeat(" ", 1<<20) + "{}"} {
		call("POST", body, "", local, 400)
	}
	q := scheduler.ForceRemoveRequest{WorkspacePath: root, WorkItemID: item.ID, RunID: "solo", Path: h.Path, ExpectedHead: h.InitialHead, Confirm: true}
	encode := func() string { v, _ := json.Marshal(q); return string(v) }
	valid := encode()
	call("POST", valid, "https://outside.example", local, 403)
	call("POST", valid, "", "192.0.2.1", 403)
	q.Confirm = false
	call("POST", encode(), "", local, 409)
	q.Confirm = true
	q.ExpectedHead = "stale"
	call("POST", encode(), "", local, 409)
	q.WorkspacePath = t.TempDir()
	call("POST", encode(), "", local, 409)
	if _, err := os.Stat(h.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE runs SET status='merge_pending' WHERE id='solo'"); err != nil {
		t.Fatal(err)
	}
	var conflict struct{ Code string }
	response := call("POST", valid, "", local, 409)
	if json.Unmarshal([]byte(response), &conflict) != nil || conflict.Code != "run-not-terminal" {
		t.Fatal(response)
	}
	if _, err := db.Exec("UPDATE runs SET status='done' WHERE id='solo'"); err != nil {
		t.Fatal(err)
	}
	var result scheduler.ForceRemoveResult
	body := call("POST", valid, "http://localhost", local, 200)
	if json.Unmarshal([]byte(body), &result) != nil || result.Removed != 1 || result.Path != h.Path || result.FreedBytes <= 0 {
		t.Fatal(body)
	}
	if _, err := os.Stat(h.Path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	call("POST", valid, "", local, 409)
}
