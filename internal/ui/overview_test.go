package ui

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestCollectOverviewAcrossWorkspacesAndStates(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	root := t.TempDir()
	wsA := filepath.Join(root, "team-a", "app")
	wsB := filepath.Join(root, "team-b", "app")
	wsUntouched := filepath.Join(root, "untouched")
	for _, dir := range []string{wsA, wsB, wsUntouched} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Workspace A: one running work item with a live lease + one done work item.
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: wsA,
		ID:            "wi-running",
		Title:         "Live Background Task",
		Objective:     "Run live task",
		Nodes: []workflow.TaskNode{
			{ID: "n1", Title: "Step 1", Role: "implementer"},
			{ID: "n2", Title: "Step 2", Role: "implementer"},
		},
		Edges: []workflow.TaskEdge{{FromNodeID: "n1", ToNodeID: "n2"}},
	}); err != nil {
		t.Fatalf("create wi-running: %v", err)
	}
	claimed, err := wf.ClaimNode(ctx, wsA, "wi-running", "n1")
	if err != nil || claimed == nil {
		t.Fatalf("claim n1: %v", err)
	}
	if _, err := wf.SubmitNodeResult(ctx, workflow.SubmitNodeResultInput{
		WorkspaceRoot:  wsA,
		WorkItemID:     "wi-running",
		NodeID:         "n1",
		ExecutionToken: claimed.ExecutionToken,
		Status:         "pass",
		Summary:        "n1 done",
		EvidenceRefs:   []string{"file:a.go"},
	}); err != nil {
		t.Fatalf("submit n1: %v", err)
	}
	if _, err := wf.ClaimNode(ctx, wsA, "wi-running", "n2"); err != nil {
		t.Fatalf("claim n2: %v", err)
	}

	dbA, err := wf.DB(ctx, wsA)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	host, _ := os.Hostname()
	if _, err := dbA.ExecContext(ctx, `
		INSERT INTO runs (id, work_item_id, mode, provider, status, current_iteration, max_iterations, created_at, updated_at)
		VALUES ('run:solo:live', 'wi-running', 'solo', 'codex', 'running', 2, 20, ?, ?)
	`, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := dbA.ExecContext(ctx, `
		INSERT INTO run_turns (id, run_id, work_item_id, node_id, iteration, phase_state, elapsed_ms, started_at)
		VALUES ('turn:2', 'run:solo:live', 'wi-running', 'n2', 2, 'started', 0, ?)
	`, now.Add(-30*time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := dbA.ExecContext(ctx, `
		INSERT INTO run_leases (lease_key, run_id, owner_pid, hostname, acquired_at, heartbeat_at, expires_at)
		VALUES ('workitem:wi-running', 'run:solo:live', ?, ?, ?, ?, ?)
	`, os.Getpid(), host, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Add(2*time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	// Workspace B: one idle work item and one blocked work item.
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: wsB,
		ID:            "wi-idle",
		Title:         "Queued Task",
		Objective:     "Queued",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: wsB,
		ID:            "wi-blocked",
		Title:         "Blocked Task",
		Objective:     "Blocked",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, wsB, "wi-blocked", workflow.WorkBlocked, true); err != nil {
		t.Fatal(err)
	}

	snap := CollectOverview(ctx, wf, []string{wsA, wsB, wsUntouched})

	// Untouched workspace must not have .jtao created.
	if _, err := os.Stat(filepath.Join(wsUntouched, ".jtao")); !os.IsNotExist(err) {
		t.Fatalf("CollectOverview must not create .jtao in untouched workspace")
	}

	if snap.Counts.Total != 3 || snap.Counts.Running != 1 || snap.Counts.Blocked != 1 || snap.Counts.Idle != 1 {
		t.Fatalf("unexpected counts: %+v", snap.Counts)
	}

	// Verify sort order: running -> blocked -> idle.
	if snap.Items[0].ID != "wi-running" || snap.Items[1].ID != "wi-blocked" || snap.Items[2].ID != "wi-idle" {
		t.Fatalf("unexpected item ordering: %s, %s, %s", snap.Items[0].ID, snap.Items[1].ID, snap.Items[2].ID)
	}

	// Duplicate repo basenames should be disambiguated with parent dir.
	if snap.Items[0].ProjectLabel != "team-a/app" || snap.Items[1].ProjectLabel != "team-b/app" {
		t.Fatalf("expected disambiguated project labels, got %q and %q", snap.Items[0].ProjectLabel, snap.Items[1].ProjectLabel)
	}

	if !snap.Items[0].LiveProcess || snap.Items[0].DoneNodes != 1 || snap.Items[0].TotalNodes != 2 || snap.Items[0].ActiveNodeID != "n2" {
		t.Fatalf("unexpected running item progress: %+v", snap.Items[0])
	}
}

func TestCollectOverviewMergePending(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	ws := t.TempDir()
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-merge",
		Title:         "Awaiting integration",
		Objective:     "Integrate the verified commit",
		Nodes: []workflow.TaskNode{
			{ID: "final", Title: "Final gate", Role: "reviewer", NodeKind: workflow.NodeKindMergeGate},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-downstream",
		Title:         "Downstream task",
		Objective:     "Wait for the upstream commit to integrate",
		DependsOn:     []workflow.WorkItemDependency{{WorkItemID: "wi-merge", Require: "done"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, ws, "wi-merge", workflow.WorkMergePending, false); err != nil {
		t.Fatal(err)
	}

	const hash = "5d549acad2fa67608e54666fa564c1cb42705aaf"
	wtJSON, err := json.Marshal(runner.WorktreeHandle{
		Enabled:           true,
		Preserved:         true,
		Path:              filepath.Join(ws, "isolated"),
		IntegratedCommit:  hash,
		IntegratedBranch:  "main",
		IntegrationNodeID: "final",
		IntegrationError:  "primary worktree has uncommitted changes that overlap incoming commits (src/conflict.go, README.md)",
	})
	if err != nil {
		t.Fatal(err)
	}
	db, err := wf.DB(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO runs (id, work_item_id, mode, provider, status, worktree_json, created_at, updated_at)
		VALUES ('run:solo:merge', 'wi-merge', 'solo', 'codex', 'merge_pending', ?, ?, ?)
	`, string(wtJSON), now, now); err != nil {
		t.Fatal(err)
	}

	snap := CollectOverview(ctx, wf, []string{ws})
	if snap.Counts != (OverviewCounts{Total: 2, MergePending: 1, Idle: 1}) {
		t.Fatalf("unexpected counts: %+v", snap.Counts)
	}
	item := snap.Items[0]
	if item.State != StateMergePending || item.IntegrationNodeID != "final" || len(item.Nodes) != 1 || item.Nodes[0].NodeKind != workflow.NodeKindMergeGate {
		t.Fatalf("expected merge pending with the selected gate: %+v", item)
	}
	if item.Commit == nil || item.Commit.Hash != hash || item.Commit.Integrated || item.CanPush {
		t.Fatalf("expected a preserved commit awaiting integration: %+v", item)
	}
	info := item.Integration
	if info == nil || info.Status != "dirty-primary" || !slices.Equal(info.DirtyFiles, []string{"src/conflict.go", "README.md"}) ||
		info.CommitHash != hash || item.StatusLine != info.Summary {
		t.Fatalf("expected dirty files and commit in integration details: %+v", info)
	}
	deps := snap.Items[1].DependsOn
	if len(deps) != 1 || deps[0].Status != "merge_pending" || deps[0].Satisfied || deps[0].Failed {
		t.Fatalf("expected downstream to wait for integration: %+v", deps)
	}
}

func TestDeriveProgressStateMergePending(t *testing.T) {
	for _, test := range []struct {
		name        string
		workStatus  workflow.WorkItemStatus
		runStatus   string
		live        bool
		blockedNode bool
		want        ProgressState
	}{
		{"pending over blocked node", workflow.WorkBlocked, "merge_pending", false, true, StateMergePending},
		{"pending during lease release", workflow.WorkExecuting, "merge_pending", true, false, StateMergePending},
		{"dependency wait", workflow.WorkExecuting, "waiting", true, false, StateWaiting},
		{"blocked run", workflow.WorkBlocked, "blocked", false, true, StateBlocked},
		{"cancelled with stale run", workflow.WorkCancelled, "merge_pending", false, false, StateCancelled},
		{"done with stale run", workflow.WorkDone, "merge_pending", false, false, StateDone},
	} {
		t.Run(test.name, func(t *testing.T) {
			detail := workflow.WorkItemDetail{WorkItem: workflow.WorkItem{Status: test.workStatus}}
			run := &scheduler.RunSnapshot{Run: scheduler.RunRecord{Status: test.runStatus}, LiveProcess: test.live}
			if got := deriveProgressState(detail, run, test.blockedNode); got != test.want {
				t.Fatalf("state = %q, want %q", got, test.want)
			}
		})
	}
}

func TestServerOverviewExposesDelivery(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	ws := t.TempDir()
	const workItemID = "wi-release"
	const branch = "release/wi-release"
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            workItemID,
		Title:         "Branch release",
		Objective:     "Publish a release branch",
		IsolationMode: workflow.IsolationDirect,
		DeliveryMode:  workflow.DeliveryBranchRelease,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, ws, workItemID, workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	if err := wf.MarkWorkItemReadyForRelease(ctx, ws, workItemID, branch); err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		Workflow: wf,
		ResolveWorkspaces: func() ([]string, error) {
			return []string{ws}, nil
		},
	}
	res := httptest.NewRecorder()
	srv.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/overview", nil))
	if res.Code != http.StatusOK {
		t.Fatalf("GET /api/overview returned %d: %s", res.Code, res.Body)
	}
	var snap struct {
		Workspaces []WorkspaceSummary `json:"workspaces"`
		Items      []map[string]any   `json:"items"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Items) != 1 {
		t.Fatalf("got %d items, want 1", len(snap.Items))
	}
	for key, want := range map[string]any{
		"isolationMode": "direct",
		"deliveryMode":  "branch_release",
		"deliveryState": "ready_for_release",
		"deliveryRef":   branch,
	} {
		if got := snap.Items[0][key]; got != want {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}
	pending := snap.Workspaces[0].DeliverySummary.PendingReleaseBranches
	if len(pending) != 1 || pending[0].WorkItemID != workItemID || pending[0].Branch != branch || pending[0].Title != "Branch release" {
		t.Fatalf("%+v", pending)
	}
	const path = "/api/workitems/mark-released"
	body := fmt.Sprintf(`{"workspacePath":%q,"workItemId":%q,"prUrl":"https://example.org/1"}`, ws, workItemID)
	deliveryRequest(t, srv, path, body+"{}", 400, nil)
	deliveryRequest(t, srv, path, body, 200, nil)
	var after OverviewSnapshot
	deliveryRequest(t, srv, "/api/overview", "", 200, &after)
	if len(after.Workspaces[0].DeliverySummary.PendingReleaseBranches) != 0 || after.Items[0].DeliveryState != workflow.DeliveryReleased || after.Items[0].DeliveryRef != "https://example.org/1" {
		t.Fatalf("%+v", after)
	}
	deliveryRequest(t, srv, path, body, 409, nil)
}

func TestServerEndpointsReadOnlyAndSSE(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	ws := t.TempDir()
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-sse",
		Title:         "SSE Demo",
		Objective:     "Verify live updates",
	}); err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		Workflow:          wf,
		PollInterval:      40 * time.Millisecond,
		KeepaliveInterval: 5 * time.Second,
		ResolveWorkspaces: func() ([]string, error) {
			return []string{ws}, nil
		},
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Root page serves embedded HTML.
	res, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET / status=%d, want 200", res.StatusCode)
	}

	// 2. Non-GET requests to API are rejected (strictly read-only).
	postRes, err := http.Post(ts.URL+"/api/overview", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	postRes.Body.Close()
	if postRes.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/overview status=%d, want 405", postRes.StatusCode)
	}

	// 3. GET /api/overview returns snapshot JSON.
	ovRes, err := http.Get(ts.URL + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	var snap OverviewSnapshot
	if err := json.NewDecoder(ovRes.Body).Decode(&snap); err != nil {
		ovRes.Body.Close()
		t.Fatalf("decode overview: %v", err)
	}
	ovRes.Body.Close()
	if snap.Counts.Total != 1 || snap.Items[0].ID != "wi-sse" {
		t.Fatalf("unexpected overview payload: %+v", snap)
	}

	// 4. GET /api/events emits initial snapshot and emits update after state mutation.
	sseCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseRes, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer sseRes.Body.Close()

	reader := bufio.NewReader(sseRes.Body)
	readOverviewEvent := func() OverviewSnapshot {
		t.Helper()
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("read SSE stream: %v", err)
			}
			if strings.HasPrefix(line, "data: ") {
				var out OverviewSnapshot
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &out); err != nil {
					t.Fatalf("unmarshal SSE data: %v", err)
				}
				return out
			}
		}
	}

	first := readOverviewEvent()
	if first.Items[0].State != StateIdle {
		t.Fatalf("expected initial state idle, got %s", first.Items[0].State)
	}

	if _, err := wf.SetWorkItemStatus(ctx, ws, "wi-sse", workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}

	second := readOverviewEvent()
	if second.Items[0].State != StateDone {
		t.Fatalf("expected updated SSE state done, got %s", second.Items[0].State)
	}
}

func TestServerWorkspacePolicyEndpoint(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	workspace := t.TempDir()
	const path = "/api/config/workspace-policy"
	target := path + "?workspace=" + url.QueryEscape(workspace)

	handler := (&Server{}).Handler()
	request := func(method, target, body string) *httptest.ResponseRecorder {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequest(method, target, strings.NewReader(body)))
		return res
	}
	assertPolicy := func(res *httptest.ResponseRecorder, want scheduler.WorkspacePolicy) {
		t.Helper()
		if res.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", res.Code, res.Body)
		}
		var got scheduler.WorkspacePolicy
		if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("policy = %+v, want %+v", got, want)
		}
	}

	defaults := scheduler.WorkspacePolicy{
		IsolationMode: workflow.IsolationWorktree,
		DeliveryMode:  workflow.DeliveryMergeAndPush,
	}
	assertPolicy(request(http.MethodGet, target, ""), defaults)

	initial := scheduler.WorkspacePolicy{
		IsolationMode: workflow.IsolationDirect,
		DeliveryMode:  workflow.DeliveryLocalOnly,
	}
	assertPolicy(request(http.MethodPost, path, fmt.Sprintf(`{"workspacePath":%q,"isolationMode":"direct","deliveryMode":"local_only"}`, workspace)), initial)

	updated := scheduler.WorkspacePolicy{
		IsolationMode: workflow.IsolationDirect,
		DeliveryMode:  workflow.DeliveryBranchRelease,
	}
	assertPolicy(request(http.MethodPost, path, fmt.Sprintf(`{"workspacePath":%q,"deliveryMode":"branch_release"}`, workspace)), updated)
	assertPolicy(request(http.MethodGet, path+"?workspace="+url.QueryEscape(t.TempDir()), ""), defaults)

	for _, test := range []struct {
		name   string
		method string
		body   string
		status int
	}{
		{"missing workspace query", http.MethodGet, "", http.StatusBadRequest},
		{"missing workspace path", http.MethodPost, `{"deliveryMode":"branch_release"}`, http.StatusBadRequest},
		{"invalid JSON", http.MethodPost, "{", http.StatusBadRequest},
		{"missing modes", http.MethodPost, fmt.Sprintf(`{"workspacePath":%q}`, workspace), http.StatusBadRequest},
		{"invalid isolation mode", http.MethodPost, fmt.Sprintf(`{"workspacePath":%q,"isolationMode":"unknown"}`, workspace), http.StatusBadRequest},
		{"invalid delivery mode", http.MethodPost, fmt.Sprintf(`{"workspacePath":%q,"deliveryMode":"unknown"}`, workspace), http.StatusBadRequest},
		{"unsupported method", http.MethodPut, "", http.StatusMethodNotAllowed},
	} {
		t.Run(test.name, func(t *testing.T) {
			res := request(test.method, path, test.body)
			if res.Code != test.status {
				t.Fatalf("status = %d, want %d: %s", res.Code, test.status, res.Body)
			}
		})
	}
	assertPolicy(request(http.MethodGet, target, ""), updated)
}

func TestServerControlEndpointsAndCORS(t *testing.T) {
	wf := workflow.NewService()
	defer wf.Close()

	var stoppedReq StopRequest
	var resumedReq ResumeRequest
	var startedReq StartRequest
	var pushedReq PushRequest
	var scannedRoot string

	srv := &Server{
		Workflow: wf,
		StopFunc: func(_ context.Context, req StopRequest) (*scheduler.StopRunResult, error) {
			stoppedReq = req
			return &scheduler.StopRunResult{
				Run:       scheduler.RunRecord{ID: req.RunID, WorkItemID: req.WorkItemID, Status: "stopped"},
				Immediate: true,
			}, nil
		},
		ResumeFunc: func(_ context.Context, req ResumeRequest) (scheduler.BackgroundStartResult, error) {
			resumedReq = req
			return scheduler.BackgroundStartResult{
				RunID:      "run:solo:resumed",
				WorkItemID: req.WorkItemID,
				Mode:       "solo",
				Status:     "running",
			}, nil
		},
		StartFunc: func(_ context.Context, req StartRequest) (scheduler.BackgroundStartResult, error) {
			startedReq = req
			return scheduler.BackgroundStartResult{
				RunID:      "run:solo:new",
				WorkItemID: req.WorkItemID,
				Mode:       "solo",
				Status:     "running",
			}, nil
		},
		PushFunc: func(_ context.Context, req PushRequest) (runner.PushWorktreeResult, error) {
			pushedReq = req
			return runner.PushWorktreeResult{
				PrimaryWorktree: req.WorkspacePath,
				Branch:          "main",
				Remote:          "origin",
			}, nil
		},
		ScanFunc: func(rootDir string, _ int) ([]string, error) {
			scannedRoot = rootDir
			return []string{"/tmp/repo-a"}, nil
		},
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Loopback Tauri origin receives CORS headers; external origin does not.
	reqAllowed, _ := http.NewRequest(http.MethodOptions, ts.URL+"/api/workitems/stop", nil)
	reqAllowed.Header.Set("Origin", "tauri://localhost")
	respAllowed, err := http.DefaultClient.Do(reqAllowed)
	if err != nil {
		t.Fatal(err)
	}
	respAllowed.Body.Close()
	if respAllowed.StatusCode != http.StatusNoContent {
		t.Fatalf("OPTIONS status=%d, want 204", respAllowed.StatusCode)
	}
	if got := respAllowed.Header.Get("Access-Control-Allow-Origin"); got != "tauri://localhost" {
		t.Fatalf("expected CORS origin tauri://localhost, got %q", got)
	}

	reqDenied, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/overview", nil)
	reqDenied.Header.Set("Origin", "https://evil.example")
	respDenied, err := http.DefaultClient.Do(reqDenied)
	if err != nil {
		t.Fatal(err)
	}
	respDenied.Body.Close()
	if got := respDenied.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("external origin must not get CORS header, got %q", got)
	}

	// Stop endpoint.
	stopRes, err := http.Post(ts.URL+"/api/workitems/stop", "application/json",
		strings.NewReader(`{"workspacePath":"/repo","workItemId":"wi-1","runId":"run:1"}`))
	if err != nil {
		t.Fatal(err)
	}
	stopRes.Body.Close()
	if stopRes.StatusCode != http.StatusOK || stoppedReq.WorkItemID != "wi-1" || stoppedReq.RunID != "run:1" {
		t.Fatalf("unexpected stop result: status=%d req=%+v", stopRes.StatusCode, stoppedReq)
	}

	// Resume endpoint.
	resumeRes, err := http.Post(ts.URL+"/api/workitems/resume", "application/json",
		strings.NewReader(`{"workspacePath":"/repo","workItemId":"wi-1","runId":"run:1","force":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resumeRes.Body.Close()
	if resumeRes.StatusCode != http.StatusOK || resumedReq.WorkItemID != "wi-1" || !resumedReq.Force {
		t.Fatalf("unexpected resume result: status=%d req=%+v", resumeRes.StatusCode, resumedReq)
	}

	// Start endpoint.
	startRes, err := http.Post(ts.URL+"/api/workitems/start", "application/json",
		strings.NewReader(`{"workspacePath":"/repo","workItemId":"wi-2"}`))
	if err != nil {
		t.Fatal(err)
	}
	startRes.Body.Close()
	if startRes.StatusCode != http.StatusOK || startedReq.WorkItemID != "wi-2" {
		t.Fatalf("unexpected start result: status=%d req=%+v", startRes.StatusCode, startedReq)
	}

	// Push endpoint.
	pushRes, err := http.Post(ts.URL+"/api/workitems/push", "application/json",
		strings.NewReader(`{"workspacePath":"/repo","workItemId":"wi-2"}`))
	if err != nil {
		t.Fatal(err)
	}
	var pushOut runner.PushWorktreeResult
	if err := json.NewDecoder(pushRes.Body).Decode(&pushOut); err != nil {
		pushRes.Body.Close()
		t.Fatal(err)
	}
	pushRes.Body.Close()
	if pushRes.StatusCode != http.StatusOK || pushedReq.WorkspacePath != "/repo" || pushOut.Branch != "main" {
		t.Fatalf("unexpected push result: status=%d req=%+v out=%+v", pushRes.StatusCode, pushedReq, pushOut)
	}

	// Scan endpoint.
	scanRes, err := http.Post(ts.URL+"/api/workspaces/scan", "application/json",
		strings.NewReader(`{"rootDir":"/tmp/workspace"}`))
	if err != nil {
		t.Fatal(err)
	}
	var scanOut ScanResponse
	if err := json.NewDecoder(scanRes.Body).Decode(&scanOut); err != nil {
		scanRes.Body.Close()
		t.Fatal(err)
	}
	scanRes.Body.Close()
	if scanRes.StatusCode != http.StatusOK || scannedRoot != "/tmp/workspace" || scanOut.Discovered != 1 {
		t.Fatalf("unexpected scan result: status=%d root=%q out=%+v", scanRes.StatusCode, scannedRoot, scanOut)
	}
}

func TestCancelWorkItemTransitionsToTerminalStateAndBlocksRestart(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	ws := t.TempDir()
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-stuck",
		Title:         "Stuck WorkItem",
		Objective:     "Manually resolved elsewhere",
		SetActive:     true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, ws, "wi-stuck", workflow.WorkBlocked, true); err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		Workflow: wf,
		ResolveWorkspaces: func() ([]string, error) {
			return []string{ws}, nil
		},
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	res, err := http.Post(ts.URL+"/api/workitems/cancel", "application/json",
		strings.NewReader(`{"workspacePath":`+jsonQuote(ws)+`,"workItemId":"wi-stuck","reason":"resolved-manually"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/workitems/cancel status=%d, want 200", res.StatusCode)
	}

	// WorkItem is now terminal cancelled and no longer workspace active.
	active, err := wf.GetActiveWorkItem(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if active != nil {
		t.Fatalf("cancelled work item must not remain active, got %s", active.ID)
	}

	snap := CollectOverview(ctx, wf, []string{ws})
	if snap.Counts.Cancelled != 1 || snap.Counts.Blocked != 0 || snap.Items[0].State != StateCancelled {
		t.Fatalf("unexpected overview after cancel: counts=%+v item=%+v", snap.Counts, snap.Items[0])
	}

	// Solo DryRun refuses to run a cancelled WorkItem.
	soloSvc := &scheduler.SoloService{Workflow: wf}
	rep, err := soloSvc.DryRun(ctx, scheduler.SoloRunInput{WorkspaceRoot: ws, WorkItemID: "wi-stuck"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Verdict != "blocked" {
		t.Fatalf("expected cancelled work item DryRun blocked, got %+v", rep)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func setupOverviewIntegratedCommit(t *testing.T, delivery workflow.DeliveryMode) (*workflow.SQLiteService, string, string) {
	t.Helper()
	ctx := t.Context()
	repo := t.TempDir()
	bare := t.TempDir()

	runGitCmd := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v (%s)", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGitCmd(bare, "init", "--bare")
	runGitCmd(repo, "init", "-b", "main")
	runGitCmd(repo, "config", "user.name", "Test User")
	runGitCmd(repo, "config", "user.email", "test@example.com")
	runGitCmd(repo, "remote", "add", "origin", bare)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "add", "a.txt")
	runGitCmd(repo, "commit", "-m", "chore: init")
	runGitCmd(repo, "push", "-u", "origin", "main")

	// Create a new local commit that has NOT been pushed to origin yet.
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "commit", "-am", "feat(jtao): integrated local commit")
	commitSHA := runGitCmd(repo, "rev-parse", "HEAD")

	wf := workflow.NewService()
	t.Cleanup(func() { _ = wf.Close() })
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		ID:            "wi-push-state",
		Title:         "Push state verification",
		Objective:     "Verify committed vs pushed status",
		IsolationMode: workflow.IsolationWorktree,
		DeliveryMode:  delivery,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, repo, "wi-push-state", workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	db, err := wf.DB(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	wtJSON, _ := json.Marshal(runner.WorktreeHandle{
		Enabled:           true,
		IntegrationNodeID: "integrate",
		Integrated:        true,
		IntegratedCommit:  commitSHA,
		IntegratedMessage: "feat(jtao): integrated local commit",
		IntegratedBranch:  "main",
	})
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO runs (id, work_item_id, mode, provider, status, worktree_json, created_at, updated_at)
		VALUES ('run:solo:pushed', 'wi-push-state', 'solo', 'codex', 'done', ?, ?, ?)
	`, string(wtJSON), now, now); err != nil {
		t.Fatal(err)
	}
	return wf, repo, commitSHA
}

func TestOverviewReconcilesAheadWorkspaceWithAllItemsPushed(t *testing.T) {
	wf, repo, _ := setupOverviewIntegratedCommit(t, workflow.DeliveryMergeAndPush)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	git("push", "origin", "main")
	// An external push with a narrow fetch refspec leaves origin/main one commit behind.
	git("config", "remote.origin.fetch", "+refs/heads/other:refs/remotes/origin/other")
	git("commit", "--allow-empty", "-m", "unrelated change")
	git("push", "origin", "main")
	if sync := runner.InspectPrimaryGitSync(repo); sync.AheadCount != 1 {
		t.Fatalf("expected stale tracking ref, got %+v", sync)
	}

	snap := CollectOverviewWithOptions(t.Context(), wf, []string{repo}, OverviewOptions{
		RemoteSync: runner.RemoteSyncOptions{WaitBudget: 2 * time.Second},
	})
	if len(snap.Items) != 1 || snap.Items[0].Commit == nil || !snap.Items[0].Commit.Pushed {
		t.Fatalf("expected one pushed item, got %+v", snap.Items)
	}
	if len(snap.Workspaces) != 1 || snap.Workspaces[0].DeliverySummary.AheadCount != 0 {
		t.Fatalf("expected reconciled workspace with no commits ahead, got %+v", snap.Workspaces)
	}
}

func TestOverviewLocalOnlyStaysLocalDuringWorkspaceRefresh(t *testing.T) {
	wf, repo, hash := setupOverviewIntegratedCommit(t, workflow.DeliveryLocalOnly)
	snap := CollectOverviewWithOptions(t.Context(), wf, []string{repo}, OverviewOptions{
		RemoteSync: runner.RemoteSyncOptions{Force: true, WaitBudget: 2 * time.Second},
	})
	if len(snap.Items) != 1 {
		t.Fatalf("expected one local delivery, got %+v", snap.Items)
	}
	item := snap.Items[0]
	if item.State != StateDone || item.DeliveryMode != workflow.DeliveryLocalOnly || item.IntegrationNodeID != "integrate" ||
		item.Commit == nil || !item.Commit.Integrated || item.Commit.Hash != hash || item.Commit.Branch != "main" ||
		item.Commit.Pushed || item.CanPush || item.Integration != nil {
		t.Fatalf("unexpected local delivery: %+v, commit=%+v", item, item.Commit)
	}
	sync := runner.ApplyCachedRemoteGitSync(runner.InspectPrimaryGitSync(repo))
	if !sync.RemoteVerified || sync.AheadCount != 1 {
		t.Fatalf("workspace refresh should preserve the real unpushed commit: %+v", sync)
	}
}

func TestOverviewCommitPushedStatusHidesPushButton(t *testing.T) {
	ctx := t.Context()
	wf, repo, _ := setupOverviewIntegratedCommit(t, workflow.DeliveryMergeAndPush)

	// Before push: integrated=true, pushed=false, canPush=true.
	before := CollectOverview(ctx, wf, []string{repo})
	if len(before.Items) != 1 || before.Items[0].Commit == nil {
		t.Fatalf("expected item with commit metadata, got %+v", before.Items)
	}
	if !before.Items[0].Commit.Integrated || before.Items[0].Commit.Pushed || !before.Items[0].CanPush {
		t.Fatalf("expected committed-not-pushed before push, got canPush=%v commit=%+v", before.Items[0].CanPush, before.Items[0].Commit)
	}

	// Push primary worktree -> now pushed=true and canPush=false (Push button hidden).
	if _, err := runner.PushPrimaryWorktree(ctx, repo); err != nil {
		t.Fatalf("PushPrimaryWorktree: %v", err)
	}
	after := CollectOverview(ctx, wf, []string{repo})
	if !after.Items[0].Commit.Pushed || after.Items[0].CanPush {
		t.Fatalf("expected pushed=true and canPush=false after push, got canPush=%v commit=%+v", after.Items[0].CanPush, after.Items[0].Commit)
	}
}

func TestOverviewCommitPushedStatusSurvivesPullRebase(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	peer := t.TempDir()
	bare := t.TempDir()

	runGitCmd := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v (%s)", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGitCmd(bare, "init", "--bare")
	runGitCmd(repo, "init", "-b", "main")
	runGitCmd(repo, "config", "user.name", "Test User")
	runGitCmd(repo, "config", "user.email", "test@example.com")
	runGitCmd(repo, "remote", "add", "origin", bare)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "add", "a.txt")
	runGitCmd(repo, "commit", "-m", "chore: init")
	runGitCmd(repo, "push", "-u", "origin", "main")

	// Peer clones and pushes a new commit on origin/main.
	runGitCmd(peer, "clone", bare, ".")
	runGitCmd(peer, "config", "user.name", "Peer User")
	runGitCmd(peer, "config", "user.email", "peer@example.com")
	if err := os.WriteFile(filepath.Join(peer, "peer.txt"), []byte("peer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(peer, "add", "peer.txt")
	runGitCmd(peer, "commit", "-m", "chore: peer update")
	runGitCmd(peer, "push", "origin", "main")

	// Primary integrates a local commit before rebasing.
	if err := os.WriteFile(filepath.Join(repo, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "add", "feature.txt")
	runGitCmd(repo, "commit", "-m", "feat: rebased work item commit")
	originalSHA := runGitCmd(repo, "rev-parse", "HEAD")

	wf := workflow.NewService()
	defer wf.Close()
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		ID:            "wi-rebased-push",
		Title:         "Rebased push verification",
		Objective:     "Verify pushed status remains accurate after git pull --rebase",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, repo, "wi-rebased-push", workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	db, err := wf.DB(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	wtJSON, _ := json.Marshal(runner.WorktreeHandle{
		Enabled:           true,
		Integrated:        true,
		IntegratedCommit:  originalSHA,
		IntegratedMessage: "feat: rebased work item commit",
		IntegratedBranch:  "main",
	})
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO runs (id, work_item_id, mode, provider, status, worktree_json, created_at, updated_at)
		VALUES ('run:solo:rebased', 'wi-rebased-push', 'solo', 'codex', 'done', ?, ?, ?)
	`, string(wtJSON), now, now); err != nil {
		t.Fatal(err)
	}

	// Rebase locally (rewrites originalSHA to a new SHA), before pushing.
	runGitCmd(repo, "pull", "--rebase", "origin", "main")
	rebasedSHA := runGitCmd(repo, "rev-parse", "HEAD")
	if rebasedSHA == originalSHA {
		t.Fatalf("expected pull --rebase to rewrite commit SHA")
	}

	beforePush := CollectOverview(ctx, wf, []string{repo})
	if len(beforePush.Items) != 1 || beforePush.Items[0].Commit == nil {
		t.Fatalf("expected item with commit metadata, got %+v", beforePush.Items)
	}
	if !beforePush.Items[0].Commit.Integrated || beforePush.Items[0].Commit.Pushed || !beforePush.Items[0].CanPush {
		t.Fatalf("expected committed-not-pushed with canPush=true after local rebase, got canPush=%v commit=%+v", beforePush.Items[0].CanPush, beforePush.Items[0].Commit)
	}

	// Push rebased commit -> old recorded SHA should now resolve as pushed=true and canPush=false.
	if _, err := runner.PushPrimaryWorktree(ctx, repo); err != nil {
		t.Fatalf("PushPrimaryWorktree: %v", err)
	}
	afterPush := CollectOverview(ctx, wf, []string{repo})
	if !afterPush.Items[0].Commit.Pushed || afterPush.Items[0].CanPush {
		t.Fatalf("expected pushed=true and canPush=false after pushing rebased commit, got canPush=%v commit=%+v", afterPush.Items[0].CanPush, afterPush.Items[0].Commit)
	}
}

func TestBuildWorkItemIntegrationClassifiesConflictAndDirtyPrimary(t *testing.T) {
	conflictWT := &runner.WorktreeHandle{
		Enabled:          true,
		Path:             "/tmp/wt/repo",
		Integrated:       false,
		IntegratedCommit: "5d549acad2fa67608e54666fa564c1cb42705aaf",
		IntegratedBranch: "feature-7549",
		IntegrationError: "rebase onto primary feature-7549 (6bd0a28e) conflicted; worktree preserved at /tmp/wt/repo (Auto-merging src/app.tsx\nCONFLICT (content): Merge conflict in src/app.tsx\nCONFLICT (content): Merge conflict in tests/unit/app.test.tsx\nerror: could not apply 5d549ac)",
	}
	conflictInfo := buildWorkItemIntegration(conflictWT, "", "feature-7549", true)
	if conflictInfo == nil {
		t.Fatalf("expected non-nil conflict integration info")
	}
	if conflictInfo.Status != "conflict" {
		t.Fatalf("expected status=conflict, got %q", conflictInfo.Status)
	}
	if len(conflictInfo.ConflictFiles) != 2 || conflictInfo.ConflictFiles[0] != "src/app.tsx" || conflictInfo.ConflictFiles[1] != "tests/unit/app.test.tsx" {
		t.Fatalf("unexpected conflict files: %#v", conflictInfo.ConflictFiles)
	}
	if !strings.Contains(conflictInfo.Summary, "Rebase 冲突") || !strings.Contains(conflictInfo.Summary, "feature-7549") {
		t.Fatalf("unexpected conflict summary: %q", conflictInfo.Summary)
	}

	dirtyWT := &runner.WorktreeHandle{
		Enabled:          true,
		Path:             "/tmp/wt/repo",
		Integrated:       false,
		IntegratedCommit: "5d549acad2fa67608e54666fa564c1cb42705aaf",
		IntegratedBranch: "main",
		IntegrationError: "worktree committed (5d549aca) at /tmp/wt/repo, paused integration because primary worktree has uncommitted changes (src/index.ts, README.md); commit/clean primary worktree and resume to integrate",
	}
	dirtyInfo := buildWorkItemIntegration(dirtyWT, "", "main", true)
	if dirtyInfo == nil || dirtyInfo.Status != "dirty-primary" {
		t.Fatalf("expected status=dirty-primary, got %+v", dirtyInfo)
	}
	if len(dirtyInfo.DirtyFiles) != 2 || dirtyInfo.DirtyFiles[0] != "src/index.ts" || dirtyInfo.DirtyFiles[1] != "README.md" {
		t.Fatalf("unexpected dirty files: %#v", dirtyInfo.DirtyFiles)
	}

	// Integrated worktrees should not emit a blocked integration banner.
	integratedWT := &runner.WorktreeHandle{
		Enabled:          true,
		Integrated:       true,
		IntegratedCommit: "5d549acad2fa67608e54666fa564c1cb42705aaf",
		IntegrationError: "stale error",
	}
	if got := buildWorkItemIntegration(integratedWT, "", "main", false); got != nil {
		t.Fatalf("expected nil integration block when integrated=true, got %+v", got)
	}
}

func TestCollectOverviewGroupsLinkedWorktreeUnderPrimaryProject(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	root := t.TempDir()
	mainRepo := filepath.Join(root, "interest_consign_pc")
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCmd := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
		}
	}
	runGitCmd(mainRepo, "init", "-b", "main")
	runGitCmd(mainRepo, "config", "user.name", "tester")
	runGitCmd(mainRepo, "config", "user.email", "tester@example.com")
	if err := os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(mainRepo, "add", ".")
	runGitCmd(mainRepo, "commit", "-m", "init")

	linkedWT := filepath.Join(root, "worktrees", "preparation_package_modal_fixes")
	if err := os.MkdirAll(filepath.Dir(linkedWT), 0o755); err != nil {
		t.Fatal(err)
	}
	runGitCmd(mainRepo, "worktree", "add", "-b", "feat/modal", linkedWT, "HEAD")

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: mainRepo,
		ID:            "wi-main",
		Title:         "Main Task",
		Objective:     "Main",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: linkedWT,
		ID:            "wi-wt",
		Title:         "Worktree Task",
		Objective:     "Worktree",
	}); err != nil {
		t.Fatal(err)
	}

	snap := CollectOverview(ctx, wf, []string{mainRepo, linkedWT})
	if len(snap.Workspaces) != 1 {
		t.Fatalf("expected linked worktree to fold into primary project (1 workspace), got %d: %+v", len(snap.Workspaces), snap.Workspaces)
	}
	if snap.Workspaces[0].Label != "interest_consign_pc" || snap.Workspaces[0].WorkItemCount != 2 {
		t.Fatalf("unexpected grouped workspace summary: %+v", snap.Workspaces[0])
	}
	if len(snap.Items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(snap.Items))
	}

	byID := map[string]WorkItemProgress{}
	for _, it := range snap.Items {
		byID[it.ID] = it
	}
	if byID["wi-wt"].ProjectLabel != "interest_consign_pc" {
		t.Fatalf("expected linked worktree item to inherit primary ProjectLabel, got %q", byID["wi-wt"].ProjectLabel)
	}
	if byID["wi-wt"].ProjectPath != snap.Workspaces[0].Path {
		t.Fatalf("expected linked worktree ProjectPath=%q, got %q", snap.Workspaces[0].Path, byID["wi-wt"].ProjectPath)
	}
	if byID["wi-wt"].WorkspacePath != linkedWT {
		t.Fatalf("expected linked worktree WorkspacePath preserved as %q, got %q", linkedWT, byID["wi-wt"].WorkspacePath)
	}
}

func TestCollectOverviewCanPushOnlyForTaskWithOwnUnpushedHeadCommit(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}

	runGitCmd := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGitCmd(root, "init", "--bare", remote)
	runGitCmd(repo, "init", "-b", "main")
	runGitCmd(repo, "config", "user.name", "tester")
	runGitCmd(repo, "config", "user.email", "tester@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "add", ".")
	runGitCmd(repo, "commit", "-m", "initial")
	runGitCmd(repo, "remote", "add", "origin", remote)
	runGitCmd(repo, "push", "-u", "origin", "main")

	// Create one unpushed local commit on main.
	if err := os.WriteFile(filepath.Join(repo, "feature.txt"), []byte("change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "add", ".")
	runGitCmd(repo, "commit", "-m", "feat: task A commit")
	commitSHA := runGitCmd(repo, "rev-parse", "HEAD")

	// Task A owns the unpushed commit on main.
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		ID:            "wi-owner",
		Title:         "Task A",
		Objective:     "Owned commit",
	}); err != nil {
		t.Fatal(err)
	}
	// Task B has no commit metadata (e.g. older/idle/non-worktree task in same repo).
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		ID:            "wi-unrelated",
		Title:         "Task B",
		Objective:     "No commit",
	}); err != nil {
		t.Fatal(err)
	}
	// Task C recorded an integrated commit for a different branch.
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		ID:            "wi-other-branch",
		Title:         "Task C",
		Objective:     "Other branch commit",
	}); err != nil {
		t.Fatal(err)
	}

	db, err := wf.DB(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)

	ownerWT, _ := json.Marshal(runner.WorktreeHandle{
		Enabled:           true,
		Integrated:        true,
		IntegratedCommit:  commitSHA,
		IntegratedMessage: "feat: task A commit",
		IntegratedBranch:  "main",
	})
	otherBranchWT, _ := json.Marshal(runner.WorktreeHandle{
		Enabled:           true,
		Integrated:        true,
		IntegratedCommit:  commitSHA,
		IntegratedMessage: "feat: task C commit",
		IntegratedBranch:  "feature-other",
	})
	if _, err := db.ExecContext(ctx, `
		INSERT INTO runs (id, work_item_id, mode, provider, status, worktree_json, created_at, updated_at)
		VALUES
		  ('run:solo:owner', 'wi-owner', 'solo', 'codex', 'done', ?, ?, ?),
		  ('run:solo:other', 'wi-other-branch', 'solo', 'codex', 'done', ?, ?, ?)
	`, string(ownerWT), now, now, string(otherBranchWT), now, now); err != nil {
		t.Fatal(err)
	}

	snap := CollectOverview(ctx, wf, []string{repo})
	byID := map[string]WorkItemProgress{}
	for _, item := range snap.Items {
		byID[item.ID] = item
	}

	if !byID["wi-owner"].CanPush {
		t.Fatalf("expected wi-owner to have CanPush=true, got %+v", byID["wi-owner"])
	}
	if byID["wi-unrelated"].CanPush {
		t.Fatalf("expected unrelated work item without commit to have CanPush=false even when repo is ahead")
	}
	if byID["wi-other-branch"].CanPush {
		t.Fatalf("expected work item integrated on another branch to have CanPush=false")
	}

	for _, mode := range []workflow.DeliveryMode{
		workflow.DeliveryBranchRelease, workflow.DeliveryLocalOnly, workflow.DeliveryReportOnly,
	} {
		t.Run(string(mode), func(t *testing.T) {
			if err := wf.SetWorkItemPolicy(ctx, repo, "wi-owner", workflow.IsolationWorktree, mode); err != nil {
				t.Fatal(err)
			}
			items := CollectOverview(ctx, wf, []string{repo}).Items
			index := slices.IndexFunc(items, func(item WorkItemProgress) bool { return item.ID == "wi-owner" })
			if index < 0 {
				t.Fatal("overview is missing wi-owner")
			}
			if owner := items[index]; owner.DeliveryMode != mode || owner.CanPush {
				t.Fatalf("deliveryMode = %q, canPush = %t, want %q and false", owner.DeliveryMode, owner.CanPush, mode)
			}
		})
	}
}

func TestCollectOverviewSurfacesNodeRetryReasonAndAttempts(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	ws := t.TempDir()
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-retry",
		Title:         "Retry Visibility",
		Objective:     "Verify retry details",
		Nodes: []workflow.TaskNode{
			{ID: "n1", Title: "Align backend", Role: "implementer", MaxRetries: 2},
		},
	}); err != nil {
		t.Fatal(err)
	}

	db, err := wf.DB(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	handoffJSON := `{"status":"blocked","summary":"Maven verify failed on attempt 1","blockers":["missing addressId field in response DTO"]}`
	if _, err := db.ExecContext(ctx, `
		UPDATE task_nodes SET status = 'active', retry_count = 1, max_retries = 2 WHERE work_item_id = 'wi-retry' AND id = 'n1'
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO runs (id, work_item_id, mode, provider, status, current_iteration, max_iterations, created_at, updated_at)
		VALUES ('run:solo:retry', 'wi-retry', 'solo', 'codex', 'running', 2, 20, ?, ?)
	`, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO run_turns (id, run_id, work_item_id, node_id, iteration, phase_state, outcome, failure_class, elapsed_ms, handoff_json, started_at, finished_at)
		VALUES
		  ('t1', 'run:solo:retry', 'wi-retry', 'n1', 1, 'completed', 'blocked', 'no-progress', 520000, ?, ?, ?),
		  ('t2', 'run:solo:retry', 'wi-retry', 'n1', 2, 'started', '', 'none', 0, 'null', ?, '')
	`, handoffJSON, now.Add(-10*time.Minute).Format(time.RFC3339Nano), now.Add(-2*time.Minute).Format(time.RFC3339Nano), now.Add(-2*time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	snap := CollectOverview(ctx, wf, []string{ws})
	if len(snap.Items) != 1 || len(snap.Items[0].Nodes) != 1 {
		t.Fatalf("expected 1 item with 1 node, got %+v", snap.Items)
	}
	node := snap.Items[0].Nodes[0]
	if node.LastFailureLabel != "未通过/上报阻塞" {
		t.Fatalf("expected LastFailureLabel=未通过/上报阻塞, got %q", node.LastFailureLabel)
	}
	if node.RetryReason != "missing addressId field in response DTO" {
		t.Fatalf("expected RetryReason from blocker, got %q", node.RetryReason)
	}
	if len(node.Attempts) != 2 || node.Attempts[0].Attempt != 1 || node.Attempts[1].Attempt != 2 {
		t.Fatalf("expected 2 chronological attempts, got %+v", node.Attempts)
	}
	if node.Attempts[0].ElapsedMs != 520000 || node.Attempts[1].PhaseState != "started" {
		t.Fatalf("unexpected attempt payloads: %+v", node.Attempts)
	}
}

func TestOverviewOriginTranscript(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("JTAO_STATE_DIR", "")
	t.Setenv("T3CODE_THREAD_ID", "another-thread")
	const sessionID = "shared-id"
	transcript := filepath.Join(home, ".gemini", "antigravity", "brain", sessionID, ".system_generated", "logs", "transcript.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ client, wantPath string }{
		{"t3code", ""},
		{"antigravity", transcript},
		{"mcp", transcript},
	} {
		t.Run(tc.client, func(t *testing.T) {
			ws := t.TempDir()
			wf := workflow.NewService()
			defer wf.Close()
			if _, err := wf.CreateWorkItem(t.Context(), workflow.CreateWorkItemInput{
				WorkspaceRoot: ws, Title: "origin", OriginTopicID: "topic-7", OriginClient: tc.client, OriginSessionID: sessionID,
			}); err != nil {
				t.Fatal(err)
			}
			snap := CollectOverview(t.Context(), wf, []string{ws})
			if len(snap.Items) != 1 {
				t.Fatalf("expected one WorkItem, got %d", len(snap.Items))
			}
			item := snap.Items[0]
			if item.OriginTopicID != "topic-7" || item.OriginClient != tc.client || item.OriginSessionID != sessionID || item.OriginTranscriptPath != tc.wantPath {
				t.Fatalf("unexpected origin %q/%q with transcript %q", item.OriginClient, item.OriginSessionID, item.OriginTranscriptPath)
			}
		})
	}
}

func TestServerArchiveAndWorkItemLogEndpoints(t *testing.T) {
	ctx := context.Background()
	wf := workflow.NewService()
	defer wf.Close()

	ws := t.TempDir()
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot:   ws,
		ID:              "wi-archive-test",
		Title:           "Archive & Log Test",
		Objective:       "Test archive and log tail",
		OriginClient:    "antigravity",
		OriginSessionID: "sess-1234",
		Nodes: []workflow.TaskNode{
			{ID: "n1", Title: "Step 1", Role: "implementer"},
			{ID: "n2", Title: "Step 2", Role: "verifier"},
		},
		Edges: []workflow.TaskEdge{{FromNodeID: "n1", ToNodeID: "n2"}},
	}); err != nil {
		t.Fatal(err)
	}

	// Write a fake run and log file.
	db, err := wf.DB(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO runs (id, work_item_id, mode, provider, status, created_at, updated_at)
		VALUES ('run:solo:logtest', 'wi-archive-test', 'solo', 'codex', 'done', ?, ?)
	`, now, now); err != nil {
		t.Fatal(err)
	}
	wfDir, err := workflow.ResolveWorkflowDir(ws)
	if err != nil {
		t.Fatal(err)
	}
	logPath := scheduler.RunLogPath(wfDir, "run:solo:logtest")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("line-1\nline-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := &Server{
		Workflow: wf,
		ResolveWorkspaces: func() ([]string, error) {
			return []string{ws}, nil
		},
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Archiving non-terminal work item must be rejected (409).
	body := strings.NewReader(`{"workspacePath":"` + ws + `","workItemId":"wi-archive-test","archived":true}`)
	resp, err := http.Post(ts.URL+"/api/workitems/archive", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 when archiving active work item, got %d", resp.StatusCode)
	}

	// Mark terminal done, then archive succeeds.
	if _, err := wf.SetWorkItemStatus(ctx, ws, "wi-archive-test", workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	body = strings.NewReader(`{"workspacePath":"` + ws + `","workItemId":"wi-archive-test","archived":true}`)
	resp, err = http.Post(ts.URL+"/api/workitems/archive", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 archiving done work item, got %d", resp.StatusCode)
	}

	snap := CollectOverview(ctx, wf, []string{ws})
	if snap.Counts.Archived != 1 || snap.Counts.Total != 0 {
		t.Fatalf("expected Counts.Archived=1 and Counts.Total=0, got %+v", snap.Counts)
	}
	if len(snap.Items) != 1 || !snap.Items[0].Archived || len(snap.Items[0].Edges) != 1 || snap.Items[0].OriginSessionID != "sess-1234" {
		t.Fatalf("unexpected overview item metadata: %+v", snap.Items)
	}

	// Fetch log endpoint.
	logResp, err := http.Get(ts.URL + "/api/workitems/log?workspace=" + ws + "&workItemId=wi-archive-test")
	if err != nil {
		t.Fatal(err)
	}
	defer logResp.Body.Close()
	if logResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /api/workitems/log, got %d", logResp.StatusCode)
	}
	var logPayload WorkItemLogResponse
	if err := json.NewDecoder(logResp.Body).Decode(&logPayload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logPayload.Content, "line-2") {
		t.Fatalf("expected log content to include line-2, got %q", logPayload.Content)
	}
}

func TestServerConcurrencyConfigAPI(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	wf := workflow.NewService()
	defer wf.Close()

	srv := &Server{
		Workflow: wf,
		ResolveWorkspaces: func() ([]string, error) {
			return nil, nil
		},
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// GET returns host-specific slot defaults and the default memory guard.
	getRes, err := http.Get(ts.URL + "/api/config/concurrency")
	if err != nil {
		t.Fatal(err)
	}
	defer getRes.Body.Close()
	if getRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on GET concurrency, got %d", getRes.StatusCode)
	}
	var initial scheduler.ConcurrencyStatus
	if err := json.NewDecoder(getRes.Body).Decode(&initial); err != nil {
		t.Fatal(err)
	}
	defaults := scheduler.DefaultConcurrencyConfig()
	if initial.MaxConcurrentRuns != defaults.MaxConcurrentRuns || initial.MaxConcurrentPerWorkspace != defaults.MaxConcurrentPerWorkspace ||
		initial.MaxConcurrentVerifies != 1 || initial.ActiveVerifies != 0 || initial.QueuedVerifies != 0 ||
		!initial.MemoryGuardEnabled || initial.MinAvailableMemoryPct != 25 || initial.MemoryGuardTriggered {
		t.Fatalf("expected default concurrency settings, got %+v", initial)
	}

	// POST updates limits and persists to config.json.
	slot, err := scheduler.AcquireVerifySlot(t.Context(), "run:verify-api", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Release()
	postRes, err := http.Post(ts.URL+"/api/config/concurrency", "application/json", strings.NewReader(`{"maxConcurrentRuns":5,"maxConcurrentPerWorkspace":1,"maxConcurrentVerifies":0}`))
	if err != nil {
		t.Fatal(err)
	}
	defer postRes.Body.Close()
	if postRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on POST concurrency, got %d", postRes.StatusCode)
	}
	updated := scheduler.ConcurrencyStatus{MaxConcurrentVerifies: 1}
	if err := json.NewDecoder(postRes.Body).Decode(&updated); err != nil {
		t.Fatal(err)
	}
	if updated.MaxConcurrentRuns != 5 || updated.MaxConcurrentPerWorkspace != 1 || updated.MaxConcurrentVerifies != 0 || updated.ActiveVerifies != 1 {
		t.Fatalf("expected updated 5/1/0 with one verify active, got %+v", updated)
	}
	if !updated.MemoryGuardEnabled || updated.MinAvailableMemoryPct != 25 {
		t.Fatalf("expected slot update to preserve the default memory guard, got %+v", updated)
	}

	guardRes, err := http.Post(ts.URL+"/api/config/concurrency", "application/json", strings.NewReader(`{"memoryGuardEnabled":false,"minAvailableMemoryPct":0}`))
	if err != nil {
		t.Fatal(err)
	}
	defer guardRes.Body.Close()
	if guardRes.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on memory guard update, got %d", guardRes.StatusCode)
	}
	if err := json.NewDecoder(guardRes.Body).Decode(&updated); err != nil {
		t.Fatal(err)
	}
	if updated.MemoryGuardEnabled || updated.MinAvailableMemoryPct != 0 || updated.MaxConcurrentRuns != 5 || updated.MaxConcurrentPerWorkspace != 1 || updated.MaxConcurrentVerifies != 0 {
		t.Fatalf("expected memory guard change to preserve 5/1/0 slots, got %+v", updated)
	}

	// Overview snapshot carries the updated concurrency config.
	ovRes, err := http.Get(ts.URL + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	defer ovRes.Body.Close()
	var snap OverviewSnapshot
	if err := json.NewDecoder(ovRes.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if snap.Concurrency == nil || snap.Concurrency.MaxConcurrentRuns != 5 || snap.Concurrency.MaxConcurrentPerWorkspace != 1 ||
		snap.Concurrency.MaxConcurrentVerifies != 0 || snap.Concurrency.ActiveVerifies != 1 || snap.Concurrency.MemoryGuardEnabled || snap.Concurrency.MinAvailableMemoryPct != 0 {
		t.Fatalf("expected overview concurrency 5/1/0 with one verify active and the guard disabled, got %+v", snap.Concurrency)
	}

	for _, body := range []string{`{"maxConcurrentRuns":-2}`, `{"maxConcurrentVerifies":-1}`, `{"minAvailableMemoryPct":101}`} {
		badRes, err := http.Post(ts.URL+"/api/config/concurrency", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		badRes.Body.Close()
		if badRes.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", body, badRes.StatusCode)
		}
	}
}

func TestOverviewReconcilesStaleLocalTrackingRefAndSingleBranchRefspec(t *testing.T) {
	runner.ResetRemoteGitSyncCacheForTest()
	defer runner.ResetRemoteGitSyncCacheForTest()

	ctx := context.Background()
	bare := t.TempDir()
	repo := t.TempDir()

	runGitCmd := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v (%s)", args, dir, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGitCmd(bare, "init", "--bare")
	runGitCmd(repo, "init", "-b", "feature-9")
	runGitCmd(repo, "config", "user.name", "Test User")
	runGitCmd(repo, "config", "user.email", "test@example.com")
	runGitCmd(repo, "remote", "add", "origin", bare)
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "add", "base.txt")
	runGitCmd(repo, "commit", "-m", "chore: init")
	runGitCmd(repo, "push", "-u", "origin", "feature-9")

	branch := "feature-33"
	runGitCmd(repo, "checkout", "-b", branch)
	runGitCmd(repo, "push", "-u", "origin", branch)
	// Narrow fetch refspec to a different branch so Git never refreshes refs/remotes/origin/feature-33.
	runGitCmd(repo, "config", "remote.origin.fetch", "+refs/heads/feature-9:refs/remotes/origin/feature-9")

	if err := os.WriteFile(filepath.Join(repo, "es.txt"), []byte("sync fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "add", "es.txt")
	runGitCmd(repo, "commit", "-m", "fix: es sync")
	commit1 := runGitCmd(repo, "rev-parse", "HEAD")

	wf := workflow.NewService()
	defer wf.Close()
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		ID:            "fix-es-sync",
		Title:         "Fix ES sync",
		Objective:     "Verify remote push status under single-branch refspec",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, repo, "fix-es-sync", workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	db, err := wf.DB(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	insertDoneRun := func(runID, workItemID, sha, msg string) {
		t.Helper()
		wtJSON, _ := json.Marshal(runner.WorktreeHandle{
			Enabled:           true,
			Integrated:        true,
			IntegratedCommit:  sha,
			IntegratedMessage: msg,
			IntegratedBranch:  branch,
		})
		now := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := db.ExecContext(ctx, `
			INSERT INTO runs (id, work_item_id, mode, provider, status, worktree_json, created_at, updated_at)
			VALUES (?, ?, 'solo', 'codex', 'done', ?, ?, ?)
		`, runID, workItemID, string(wtJSON), now, now); err != nil {
			t.Fatal(err)
		}
	}
	insertDoneRun("run:solo:es-1", "fix-es-sync", commit1, "fix: es sync")

	srv := &Server{
		Workflow: wf,
		ResolveWorkspaces: func() ([]string, error) {
			return []string{repo}, nil
		},
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	fetchSnap := func(path string) OverviewSnapshot {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d", path, resp.StatusCode)
		}
		var snap OverviewSnapshot
		if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
			t.Fatal(err)
		}
		return snap
	}

	// 1. Before external push: pending push with canPush=true.
	before := fetchSnap("/api/overview")
	if len(before.Items) != 1 || before.Items[0].Commit == nil {
		t.Fatalf("expected 1 item with commit, got %+v", before.Items)
	}
	if before.Items[0].Commit.Pushed || !before.Items[0].CanPush || before.Items[0].PrimaryAhead != 1 {
		t.Fatalf("expected unpushed before push, got canPush=%v ahead=%d commit=%+v",
			before.Items[0].CanPush, before.Items[0].PrimaryAhead, before.Items[0].Commit)
	}

	// 2. External git push updates remote, while local refs/remotes/origin/feature-33 stays stale.
	runGitCmd(repo, "push", "-u", "origin", branch)
	if staleRef := runGitCmd(repo, "rev-parse", "refs/remotes/origin/"+branch); staleRef == commit1 {
		t.Fatalf("expected local tracking ref to remain stale under single-branch fetch refspec")
	}

	// Even if archived on the current primary branch, remote reconciliation still marks it pushed.
	if _, err := wf.SetWorkItemArchived(ctx, repo, "fix-es-sync", true); err != nil {
		t.Fatal(err)
	}
	runner.ResetRemoteGitSyncCacheForTest()
	afterArchivedExternal := fetchSnap("/api/overview")
	if !afterArchivedExternal.Items[0].Archived || !afterArchivedExternal.Items[0].Commit.Pushed || afterArchivedExternal.Items[0].CanPush || afterArchivedExternal.Items[0].PrimaryAhead != 0 {
		t.Fatalf("expected archived item on current branch to reconcile as pushed=true, got %+v", afterArchivedExternal.Items[0])
	}
	if _, err := wf.SetWorkItemArchived(ctx, repo, "fix-es-sync", false); err != nil {
		t.Fatal(err)
	}

	// Forced remote sync via /api/overview?syncRemote=1 immediately detects pushed=true.
	afterExternal := fetchSnap("/api/overview?syncRemote=1")
	if !afterExternal.Items[0].Commit.Pushed || afterExternal.Items[0].CanPush || afterExternal.Items[0].PrimaryAhead != 0 {
		t.Fatalf("expected pushed=true canPush=false ahead=0 after external push + syncRemote=1, got canPush=%v ahead=%d commit=%+v",
			afterExternal.Items[0].CanPush, afterExternal.Items[0].PrimaryAhead, afterExternal.Items[0].Commit)
	}

	// 3. Another commit pushed externally (still stale local ref), then user clicks UI Push (/api/workitems/push).
	if err := os.WriteFile(filepath.Join(repo, "es2.txt"), []byte("sync fix 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCmd(repo, "add", "es2.txt")
	runGitCmd(repo, "commit", "-m", "fix: es sync 2")
	commit2 := runGitCmd(repo, "rev-parse", "HEAD")
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: repo,
		ID:            "fix-es-sync-2",
		Title:         "Fix ES sync 2",
		Objective:     "Verify UI Push reconciles up-to-date single-branch refspec repo",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, repo, "fix-es-sync-2", workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	insertDoneRun("run:solo:es-2", "fix-es-sync-2", commit2, "fix: es sync 2")
	runGitCmd(repo, "push", "-u", "origin", branch)

	pushBody := strings.NewReader(fmt.Sprintf(`{"workspacePath":%q,"workItemId":"fix-es-sync-2"}`, repo))
	pushResp, err := http.Post(ts.URL+"/api/workitems/push", "application/json", pushBody)
	if err != nil {
		t.Fatal(err)
	}
	defer pushResp.Body.Close()
	if pushResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/workitems/push status=%d", pushResp.StatusCode)
	}
	var pushResult runner.PushWorktreeResult
	if err := json.NewDecoder(pushResp.Body).Decode(&pushResult); err != nil {
		t.Fatal(err)
	}
	if !pushResult.AlreadyUpToDate {
		t.Fatalf("expected AlreadyUpToDate=true after external push, got %+v", pushResult)
	}

	afterUIPush := fetchSnap("/api/overview")
	for _, item := range afterUIPush.Items {
		if item.Commit == nil || !item.Commit.Pushed || item.CanPush {
			t.Fatalf("expected item %s pushed=true canPush=false after UI push, got canPush=%v commit=%+v",
				item.ID, item.CanPush, item.Commit)
		}
	}

	// 4. Switching primary worktree to another unpushed branch keeps already-pushed items on feature-33 as pushed=true.
	runGitCmd(repo, "checkout", "-b", "other-local-branch")
	afterSwitch := fetchSnap("/api/overview")
	for _, item := range afterSwitch.Items {
		if item.Commit == nil || !item.Commit.Pushed || item.CanPush {
			t.Fatalf("expected item %s on %s to stay pushed=true after switching primary branch, got canPush=%v commit=%+v",
				item.ID, branch, item.CanPush, item.Commit)
		}
	}
}

func TestOverviewDefaultBranchAndRelease(t *testing.T) {
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_NAMESPACE"} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-b", "main")
	git("config", "user.name", "test")
	git("config", "user.email", "test@example.org")
	git("commit", "--allow-empty", "-m", "base")
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	git("switch", "-c", "dev")
	if err := os.WriteFile(filepath.Join(repo, "file"), []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}
	git("add", "file")
	git("commit", "-m", "feature")
	wf := workflow.NewService()
	defer wf.Close()
	ctx := t.Context()
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{WorkspaceRoot: repo, ID: "wi-test", Title: "feature", Objective: "ship", DeliveryMode: workflow.DeliveryBranchRelease}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.SetWorkItemStatus(ctx, repo, "wi-test", workflow.WorkDone, true); err != nil {
		t.Fatal(err)
	}
	if err := wf.MarkWorkItemReadyForRelease(ctx, repo, "wi-test", "dev"); err != nil {
		t.Fatal(err)
	}
	d := CollectOverview(ctx, wf, []string{repo}).Workspaces[0].DeliverySummary
	if d.DefaultBranch != "main" || d.AheadOfDefaultCount != 1 || len(d.PendingItems) != 1 || len(d.PendingReleaseBranches) != 1 {
		t.Fatalf("%+v", d)
	}
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	snap := CollectOverview(ctx, wf, []string{repo})
	d = snap.Workspaces[0].DeliverySummary
	if d.AheadOfDefaultCount != 0 || len(d.PendingItems) != 0 || len(d.PendingReleaseBranches) != 0 || snap.Items[0].DeliveryState != workflow.DeliveryReleased {
		t.Fatalf("%+v", d)
	}
	wi, err := wf.GetWorkItem(ctx, repo, "wi-test")
	if err != nil || wi.DeliveryState != workflow.DeliveryReleased || wi.DeliveryRef != "dev" {
		t.Fatalf("%+v %v", wi, err)
	}
}
