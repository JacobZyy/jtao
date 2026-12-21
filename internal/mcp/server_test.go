package jtaomcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JacobZyy/jtao/internal/memory"
	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestMCPServerToolDiscoveryAndRoundTrip(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	probeWorker := filepath.Join(binDir, "jtao")
	if err := os.WriteFile(probeWorker, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	mem := memory.NewService()
	defer mem.Close()
	wf := workflow.NewService()
	defer wf.Close()

	srv := NewServer(Config{
		DefaultWorkspace: ws,
		BinaryPath:       probeWorker,
		Memory:           mem,
		Workflow:         wf,
	})

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect failed: %v", err)
	}
	defer serverSession.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect failed: %v", err)
	}
	defer clientSession.Close()

	// 1. Verify all 18 memory_* + workflow_* + scheduler_* tools are advertised.
	toolsRes, err := clientSession.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if len(toolsRes.Tools) != 18 {
		t.Fatalf("expected 18 MCP tools, got %d", len(toolsRes.Tools))
	}
	properties := make(map[string]map[string]any)
	for _, tool := range toolsRes.Tools {
		input, _ := tool.InputSchema.(map[string]any)
		properties[tool.Name], _ = input["properties"].(map[string]any)
		if tool.Name == "workflow_work_create" {
			if !strings.Contains(tool.Description, "node_kind=merge") || !strings.Contains(tool.Description, "integrate (merge_gate)") {
				t.Errorf("missing worktree guidance: %s", tool.Description)
			}
			schema, err := json.Marshal(tool.InputSchema)
			if err != nil || !strings.Contains(string(schema), "command + args + env") || !strings.Contains(string(schema), "/bin/zsh -c") {
				t.Fatalf("missing verify_spec guidance in schema %s, %v", schema, err)
			}
		}
	}
	flag, _ := properties["workflow_node_claim"]["reopen_blocked"].(map[string]any)
	if flag["type"] != "boolean" {
		t.Fatalf("reopen_blocked schema: %v", flag)
	}
	checkDescription := func(tool, field string, phrases ...string) {
		t.Helper()
		property, _ := properties[tool][field].(map[string]any)
		description, _ := property["description"].(string)
		for _, phrase := range phrases {
			if !strings.Contains(description, phrase) {
				t.Errorf("%s.%s description %q is missing %q", tool, field, description, phrase)
				return
			}
		}
	}
	for _, tool := range []string{"workflow_work_create", "scheduler_solo_start"} {
		checkDescription(tool, "delivery_mode",
			"merge_and_push integrates into the primary worktree's currently checked-out branch",
			"tracks remote status", "manual UI Push button", "NEVER automatically runs git push",
			"local_only integrates into the primary checkout", "no remote fetch or push",
			"branch_release commits to a dedicated release branch", "without modifying the primary checkout",
			"report_only is read-only")
	}
	for _, tool := range []string{"scheduler_solo_start", "scheduler_team_start"} {
		checkDescription(tool, "base_ref", "sets only the starting commit", "default: HEAD",
			"merge_and_push and local_only still integrate into primary HEAD")
	}

	// 2. Call memory_write then memory_recall and verify eventId is returned (fixes AIOS MCP gap).
	writeRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "memory_write",
		Arguments: map[string]any{
			"text":         "MCP 回环测试：记住订单状态机严格单向流转",
			"work_item_id": "wi-mcp-test",
			"entities":     []string{"order-fsm"},
		},
	})
	if err != nil || writeRes.IsError {
		t.Fatalf("memory_write failed: err=%v res=%+v", err, writeRes)
	}

	recallRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "memory_recall",
		Arguments: map[string]any{
			"query": "订单状态机",
		},
	})
	if err != nil || recallRes.IsError {
		t.Fatalf("memory_recall failed: err=%v res=%+v", err, recallRes)
	}
	rawJSON, _ := json.Marshal(recallRes.StructuredContent)
	var parsed recallOut
	if err := json.Unmarshal(rawJSON, &parsed); err != nil || len(parsed.Hits) != 1 || parsed.Hits[0].ID == "" {
		t.Fatalf("expected recall hit with real ID, got raw=%s parsed=%+v", string(rawJSON), parsed)
	}

	// 3. Call workflow_work_create -> workflow_node_claim -> workflow_receipt_run -> workflow_node_submit.
	invalid, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "workflow_work_create", Arguments: map[string]any{
		"title": "Invalid merge", "nodes": []map[string]any{{"id": "combine", "title": "Merge", "node_kind": "merge"}},
	}})
	if err != nil || !invalid.IsError {
		t.Fatalf("default worktree accepted merge: %+v %v", invalid, err)
	}
	msg, _ := json.Marshal(invalid.Content)
	if !strings.Contains(string(msg), "integrate (merge_gate)") {
		t.Fatalf("unexpected rejection: %s", msg)
	}
	verifyArgs := []string{"-c", `test "$JTAO_MCP_VERIFY" = "a=*?" && echo pass`}
	verifyEnv := map[string]string{"JTAO_MCP_VERIFY": "a=*?", "JTAO_EMPTY": ""}
	createRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "workflow_work_create",
		Arguments: map[string]any{
			"id":             "mcp-e2e",
			"title":          "MCP E2E Delivery",
			"set_active":     true,
			"isolation_mode": "direct",
			"delivery_mode":  "local_only",
			"nodes": []map[string]any{
				{
					"id":    "n1",
					"title": "Verify echo",
					"verify_spec": map[string]any{
						"command":          "sh",
						"args":             verifyArgs,
						"env":              verifyEnv,
						"expectedExitCode": 0,
					},
				},
			},
		},
	})
	if err != nil || createRes.IsError {
		t.Fatalf("workflow_work_create failed: err=%v res=%+v", err, createRes)
	}
	detail, err := wf.GetWorkItem(ctx, ws, "mcp-e2e")
	if err != nil || detail == nil || detail.IsolationMode != workflow.IsolationDirect || detail.DeliveryMode != workflow.DeliveryLocalOnly {
		t.Fatalf("unexpected MCP WorkItem policy: %+v, %v", detail, err)
	}

	claimRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "workflow_node_claim",
		Arguments: map[string]any{"work_item_id": "mcp-e2e"},
	})
	if err != nil || claimRes.IsError {
		t.Fatalf("workflow_node_claim failed: err=%v res=%+v", err, claimRes)
	}
	claimBytes, _ := json.Marshal(claimRes.StructuredContent)
	var claimed workflow.ClaimedCommand
	_ = json.Unmarshal(claimBytes, &claimed)
	if claimed.ExecutionToken == "" {
		t.Fatalf("expected execution token, got %s", string(claimBytes))
	}
	if claimed.Node.VerifySpec == nil || claimed.Node.VerifySpec.Env["JTAO_MCP_VERIFY"] != "a=*?" {
		t.Fatalf("missing env in claimed verifySpec: %s", claimBytes)
	}

	first := claimed.ExecutionToken
	blocked, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "workflow_node_submit", Arguments: map[string]any{
		"work_item_id": "mcp-e2e", "node_id": "n1", "execution_token": first, "status": "needs-input", "summary": "waiting",
	}})
	if err != nil || blocked.IsError {
		t.Fatalf("block: %+v %v", blocked, err)
	}
	reopened, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "workflow_node_claim", Arguments: map[string]any{
		"work_item_id": "mcp-e2e", "node_id": "n1", "reopen_blocked": true,
	}})
	if err != nil || reopened.IsError {
		t.Fatalf("reopen: %+v %v", reopened, err)
	}
	rawClaim, _ := json.Marshal(reopened.StructuredContent)
	if err := json.Unmarshal(rawClaim, &claimed); err != nil || claimed.ExecutionToken == "" || claimed.ExecutionToken == first {
		t.Fatalf("reopened claim: %s %v", rawClaim, err)
	}

	recRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "workflow_receipt_run",
		Arguments: map[string]any{
			"work_item_id": "mcp-e2e",
			"node_id":      "n1",
			"command":      "sh",
			"args":         verifyArgs,
			"env":          verifyEnv,
		},
	})
	if err != nil || recRes.IsError {
		t.Fatalf("workflow_receipt_run failed: err=%v res=%+v", err, recRes)
	}
	recBytes, _ := json.Marshal(recRes.StructuredContent)
	var recOut struct {
		ReceiptID string `json:"receiptId"`
	}
	_ = json.Unmarshal(recBytes, &recOut)
	if recOut.ReceiptID == "" {
		t.Fatalf("expected real receiptId, got %s", string(recBytes))
	}
	for _, env := range []map[string]string{nil, {"JTAO_MCP_VERIFY": "a=*?"}, {"JTAO_MCP_VERIFY": "changed", "JTAO_EMPTY": ""}} {
		wrong := *claimed.Node.VerifySpec
		wrong.Env = env
		result, err := wf.VerifyReceipt(ctx, ws, recOut.ReceiptID, wrong)
		if err != nil || result.OK || !strings.Contains(result.Reason, "env mismatch") {
			t.Fatalf("receipt accepted wrong env %v: %+v, %v", env, result, err)
		}
	}

	subRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "workflow_node_submit",
		Arguments: map[string]any{
			"work_item_id":    "mcp-e2e",
			"node_id":         "n1",
			"execution_token": claimed.ExecutionToken,
			"status":          "pass",
			"summary":         "verified via real MCP receipt",
			"receipt_id":      recOut.ReceiptID,
		},
	})
	if err != nil || subRes.IsError {
		t.Fatalf("workflow_node_submit failed: err=%v res=%+v", err, subRes)
	}
	subBytes, _ := json.Marshal(subRes.StructuredContent)
	var adv workflow.AdvanceNodeResult
	_ = json.Unmarshal(subBytes, &adv)
	if adv.Decision != workflow.DecisionCompleted {
		t.Fatalf("expected completed, got %+v", adv)
	}

	// 4. Call scheduler_status when no runs exist -> returns found=false cleanly without error.
	stRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "scheduler_status",
		Arguments: map[string]any{},
	})
	if err != nil || stRes.IsError {
		t.Fatalf("scheduler_status failed: err=%v res=%+v", err, stRes)
	}
	stBytes, _ := json.Marshal(stRes.StructuredContent)
	var stOut schedulerStatusOut
	if err := json.Unmarshal(stBytes, &stOut); err != nil || stOut.Found {
		t.Fatalf("expected found=false when no runs exist, got %s", string(stBytes))
	}

	startRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "scheduler_solo_start",
		Arguments: map[string]any{
			"work_item_id":   "mcp-e2e",
			"isolation_mode": "readonly",
			"delivery_mode":  "report_only",
		},
	})
	if err != nil || startRes.IsError {
		t.Fatalf("scheduler_solo_start failed: err=%v res=%+v", err, startRes)
	}
	startBytes, _ := json.Marshal(startRes.StructuredContent)
	var start scheduler.BackgroundStartResult
	if err := json.Unmarshal(startBytes, &start); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(start.LogPath)
	if err != nil || !strings.Contains(string(args), "--isolation-mode\nreadonly\n--delivery-mode\nreport_only\n") {
		t.Fatalf("background launcher dropped Solo policy overrides: args=%q, err=%v", args, err)
	}
}

func TestResolveWSRejectsPluginCacheFallback(t *testing.T) {
	if _, err := resolveWS("", "/Users/demo/.codex/plugins/cache/jtao/jtao/0.2.0"); err == nil {
		t.Fatalf("expected error when fallback cwd is inside ~/.codex/plugins/ cache")
	}
	if _, err := resolveWS("", "/Users/demo/.gemini/config/plugins/jtao"); err == nil {
		t.Fatalf("expected error when fallback cwd is inside ~/.gemini/config/plugins/")
	}
	ws, err := resolveWS("/tmp/my-project", "/Users/demo/.codex/plugins/cache/jtao/jtao/0.2.0")
	if err != nil || ws != "/tmp/my-project" {
		t.Fatalf("expected explicit workspace_root to override plugin cache fallback, got ws=%q err=%v", ws, err)
	}
}

func TestMCPWorkflowReceiptRunFallbackPATHAndNotFoundError(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	fakeHome := t.TempDir()
	cargoDir := filepath.Join(fakeHome, ".cargo", "bin")
	if err := os.MkdirAll(cargoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cargoDir, "cargo"), []byte("#!/bin/sh\necho mcp-cargo-ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)
	t.Setenv("PATH", "/usr/bin:/bin")

	mem := memory.NewService()
	defer mem.Close()
	wf := workflow.NewService()
	defer wf.Close()

	srv := NewServer(Config{DefaultWorkspace: ws, Memory: mem, Workflow: wf})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()

	// 1. Minimal PATH finds cargo under simulated $HOME/.cargo/bin and returns exitCode=0.
	okRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "workflow_receipt_run",
		Arguments: map[string]any{
			"command": "cargo",
			"args":    []string{"--version"},
		},
	})
	if err != nil || okRes.IsError {
		t.Fatalf("workflow_receipt_run cargo failed: err=%v res=%+v", err, okRes)
	}
	okBytes, _ := json.Marshal(okRes.StructuredContent)
	var okOut runner.ReceiptExecOutput
	if err := json.Unmarshal(okBytes, &okOut); err != nil {
		t.Fatalf("unmarshal okOut: %v", err)
	}
	if okOut.Record.ExitCode != 0 || okOut.Record.ExecError != "" || !strings.Contains(okOut.Record.OutputExcerpt, "mcp-cargo-ok") {
		t.Fatalf("expected exit 0 from $HOME/.cargo/bin/cargo, got %+v", okOut)
	}

	// 2. Missing command persists ExecError with not found detail.
	missRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "workflow_receipt_run",
		Arguments: map[string]any{
			"command": "jtao-nonexistent-mcp-cmd",
		},
	})
	if err != nil || missRes.IsError {
		t.Fatalf("workflow_receipt_run missing failed: err=%v res=%+v", err, missRes)
	}
	missBytes, _ := json.Marshal(missRes.StructuredContent)
	var missOut runner.ReceiptExecOutput
	if err := json.Unmarshal(missBytes, &missOut); err != nil {
		t.Fatalf("unmarshal missOut: %v", err)
	}
	if missOut.Record.ExitCode != -1 || !strings.Contains(missOut.Record.ExecError, "not found") {
		t.Fatalf("expected ExecError containing not found, got %+v", missOut)
	}
	stored, err := wf.GetReceipt(ctx, ws, missOut.ReceiptID)
	if err != nil || stored == nil || !strings.Contains(stored.ExecError, "not found") {
		t.Fatalf("expected persisted receipt with ExecError, got err=%v stored=%+v", err, stored)
	}
}

func TestMCPWorkItemOriginSession(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "legacy-env")
	t.Setenv("T3CODE_THREAD_ID", " thread-1 ")
	ctx := t.Context()
	ws := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()

	srv := NewServer(Config{DefaultWorkspace: ws, Only: "workflow", Workflow: wf})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("%s failed: err=%v res=%+v", name, err, res)
		}
		return res
	}
	checkOrigin := func(id, client, sessionID string) {
		t.Helper()
		item, err := wf.GetWorkItem(ctx, ws, id)
		if err != nil || item == nil {
			t.Fatalf("load %s: item=%v err=%v", id, item, err)
		}
		if item.OriginClient != client || item.OriginSessionID != sessionID {
			t.Errorf("%s origin = %q/%q, want %q/%q", id, item.OriginClient, item.OriginSessionID, client, sessionID)
		}
	}

	refs := []workflow.ContextRef{{Ref: "t3-thread://v2/a#item=5"}, {Ref: "artifact:a"}, {Ref: "file:a"}, {Ref: "topic:a"}}
	created := call("workflow_work_create", map[string]any{"title": "automatic", "context_refs": []any{refs[0], refs[1].Ref, refs[2], refs[3].Ref}, "origin_topic_id": "topic-7"})
	status := call("workflow_status", map[string]any{"work_item_id": "automatic"})
	for _, result := range []*mcp.CallToolResult{created, status} {
		data, err := json.Marshal(result.StructuredContent)
		if err != nil || !strings.Contains(string(data), `"originTopicId":"topic-7"`) || !strings.Contains(string(data), `"contextRefs":`) {
			t.Fatalf("missing metadata: %s (%v)", data, err)
		}
		for _, r := range refs {
			if !strings.Contains(string(data), r.Ref) {
				t.Errorf("missing %s", r.Ref)
			}
		}
	}
	checkOrigin("automatic", "t3code", "thread-1")
	for _, bad := range []string{"free text", "artifact:placeholder"} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "workflow_work_create", Arguments: map[string]any{"title": "invalid", "context_refs": []string{bad}}})
		if err == nil && !res.IsError {
			t.Errorf("accepted invalid context ref %q", bad)
		}
	}
	call("workflow_work_create", map[string]any{
		"title": "create", "origin_client": "antigravity", "origin_session_id": "provider-id",
	})
	checkOrigin("create", "t3code", "thread-1")
	call("workflow_auto_gate", map[string]any{
		"message": "/plan gate", "client": "codex", "session_id": "codex-id",
	})
	checkOrigin("gate", "t3code", "thread-1")

	ack := call("workflow_auto_gate", map[string]any{"message": "ok"})
	raw, err := json.Marshal(ack.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out autoGateOut
	if err := json.Unmarshal(raw, &out); err != nil || out.WorkItem == nil || out.WorkItem.ID != "gate" {
		t.Fatalf("expected acknowledgement to reuse the T3 thread's WorkItem, got %s, %v", raw, err)
	}

	t.Setenv("T3CODE_THREAD_ID", "")
	call("workflow_work_create", map[string]any{
		"title": "legacy", "origin_client": "codex", "origin_session_id": "caller-id",
	})
	checkOrigin("legacy", "codex", "caller-id")
	call("workflow_auto_gate", map[string]any{"message": "/plan fallback", "work_item_id": "fallback"})
	checkOrigin("fallback", "antigravity", "legacy-env")
}

func TestMCPWorkCreatePersistsDependencyReasonAndMarkdown(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()

	mem := memory.NewService()
	defer mem.Close()
	wf := workflow.NewService()
	defer wf.Close()

	srv := NewServer(Config{DefaultWorkspace: ws, Memory: mem, Workflow: wf})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := srv.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()

	upRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "workflow_work_create",
		Arguments: map[string]any{
			"id":    "wi-upstream",
			"title": "Upstream contract change",
		},
	})
	if err != nil || upRes.IsError {
		t.Fatalf("upstream workflow_work_create failed: err=%v res=%+v", err, upRes)
	}

	downRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "workflow_work_create",
		Arguments: map[string]any{
			"id":              "wi-downstream",
			"title":           "Downstream consumer",
			"export_markdown": true,
			"depends_on": []map[string]any{
				{
					"work_item_id": "wi-upstream",
					"require":      "done",
					"reason":       "  consumes newly added DTO field  ",
				},
			},
		},
	})
	if err != nil || downRes.IsError {
		t.Fatalf("downstream workflow_work_create failed: err=%v res=%+v", err, downRes)
	}

	detail, err := wf.GetWorkItem(ctx, ws, "wi-downstream")
	if err != nil || detail == nil {
		t.Fatalf("load downstream work item: err=%v detail=%+v", err, detail)
	}
	if len(detail.DependsOn) != 1 || detail.DependsOn[0].Reason != "consumes newly added DTO field" {
		t.Fatalf("expected trimmed dependency reason, got %+v", detail.DependsOn)
	}
	planBytes, err := os.ReadFile(filepath.Join(ws, detail.PlanMDPath))
	if err != nil {
		t.Fatalf("read plan markdown: %v", err)
	}
	if !strings.Contains(string(planBytes), "— consumes newly added DTO field") {
		t.Fatalf("expected plan markdown to contain dependency reason, got:\n%s", string(planBytes))
	}
}
