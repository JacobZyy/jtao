package hook

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/memory"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestUserPromptSubmitZeroHitSilenceAndHitInjection(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	mem := memory.NewService()
	defer mem.Close()
	wf := workflow.NewService()
	defer wf.Close()

	// 0 hits + no active WorkItem -> must return `{}` silently AND never create .jtao/ in untouched repos.
	out, err := HandleUserPromptSubmit(ctx, mem, wf, ws, []byte(`{"prompt":"hello unrelated xyz","client":"codex"}`))
	if err != nil {
		t.Fatalf("HandleUserPromptSubmit zero-hit failed: %v", err)
	}
	if strings.TrimSpace(string(out)) != "{}" {
		t.Fatalf("expected silent {}, got %s", string(out))
	}
	if _, err := os.Stat(filepath.Join(ws, ".jtao")); !os.IsNotExist(err) {
		t.Fatalf("global hook must not pollute uninitialized workspace with .jtao/")
	}

	// Write a matching memo -> should inject recalled block without unconsumed <!--memory:--> tag.
	_, err = mem.WriteMemo(ctx, memory.WriteMemoInput{
		WorkspaceRoot: ws,
		Text:          "数据库迁移必须通过 workflow.db 的单事务完成",
	})
	if err != nil {
		t.Fatal(err)
	}

	outHit, err := HandleUserPromptSubmit(ctx, mem, wf, ws, []byte(`{"prompt":"数据库迁移 workflow.db","client":"codex"}`))
	if err != nil {
		t.Fatalf("HandleUserPromptSubmit hit failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(outHit, &parsed); err != nil {
		t.Fatalf("invalid hook JSON: %v (%s)", err, string(outHit))
	}
	ctxText, _ := parsed["additionalContext"].(string)
	if !strings.Contains(ctxText, "数据库迁移") {
		t.Fatalf("expected recalled memo in additionalContext, got %q", ctxText)
	}
	if strings.Contains(ctxText, "<!--memory:") {
		t.Fatalf("must not emit unconsumed <!--memory:--> instruction for native chat: %q", ctxText)
	}

	// Active WorkItem must NOT hide workspace-wide memos during UserPromptSubmit recall.
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "active-wi",
		Title:         "Active work",
		SetActive:     true,
	}); err != nil {
		t.Fatal(err)
	}
	outBoth, err := HandleUserPromptSubmit(ctx, mem, wf, ws, []byte(`{"prompt":"数据库迁移 workflow.db","client":"codex"}`))
	if err != nil {
		t.Fatalf("HandleUserPromptSubmit with active WorkItem failed: %v", err)
	}
	if !strings.Contains(string(outBoth), "active-wi") || !strings.Contains(string(outBoth), "数据库迁移") {
		t.Fatalf("expected both active WorkItem and general memo recalled, got %s", string(outBoth))
	}
}

func TestSessionStartPinInjectionAndPostToolOffload(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	mem := memory.NewService()
	defer mem.Close()
	wf := workflow.NewService()
	defer wf.Close()

	if _, err := mem.PinAppend(ctx, ws, "default", "- Never skip go test."); err != nil {
		t.Fatal(err)
	}
	startOut, err := HandleSessionStart(ctx, mem, wf, ws, []byte(`{}`))
	if err != nil || !strings.Contains(string(startOut), "Never skip go test.") {
		t.Fatalf("expected pinned rule in SessionStart output, got err=%v out=%s", err, string(startOut))
	}

	big, _ := json.Marshal(map[string]string{
		"tool_name":   "bash",
		"tool_output": strings.Repeat("output line\n", 300),
	})
	offOut, err := HandlePostToolUse(ctx, mem, ws, big)
	if err != nil || !strings.Contains(string(offOut), `"offloaded":true`) {
		t.Fatalf("expected post-tool offload, got err=%v out=%s", err, string(offOut))
	}
}

func TestPreToolUseBypassesInputOutsideSoloCoding(t *testing.T) {
	for _, tt := range []struct {
		name, taskNode, nodeKind, disabled string
	}{
		{name: "manual session"},
		{name: "task marker must be 1", taskNode: "true", nodeKind: "task"},
		{name: "disabled explicitly", taskNode: "1", nodeKind: "task", disabled: "1"},
		{name: "verify", nodeKind: "verify"},
		{name: "verify with inherited task marker", taskNode: "1", nodeKind: "verify"},
		{name: "merge gate", nodeKind: "merge_gate"},
		{name: "merge gate with inherited task marker", taskNode: "1", nodeKind: "merge_gate"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("JTAO_SOLO_TASK_NODE", tt.taskNode)
			t.Setenv("JTAO_SOLO_NODE_KIND", tt.nodeKind)
			t.Setenv("JTAO_DISABLE_VERIFY_FUSE", tt.disabled)
			input := strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"pnpm test"}}`)
			originalLen := input.Len()
			assertPreToolUse(t, input, false)
			if input.Len() != originalLen {
				t.Fatal("inactive hook read stdin")
			}
		})
	}
}

func TestPreToolUsePayloads(t *testing.T) {
	t.Setenv("JTAO_SOLO_TASK_NODE", "1")
	t.Setenv("JTAO_SOLO_NODE_KIND", "task")
	t.Setenv("JTAO_DISABLE_VERIFY_FUSE", "true") // Only the literal 1 disables the fuse.
	for _, tt := range []struct {
		name, input string
		deny        bool
	}{
		{"Claude Bash", `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"pnpm test","description":"test"}}`, true},
		{"Codex Bash", `{"hook_event_name":"PreToolUse","turn_id":"turn-1","tool_name":"Bash","tool_input":{"command":"npm test"}}`, true},
		{"exec_command cmd", `{"tool_name":"exec_command","tool_input":{"cmd":"yarn test"}}`, true},
		{"namespaced shell command", `{"tool_name":"functions.exec_command","tool_input":{"cmd":"vitest run"}}`, true},
		{"shell top-level command", `{"tool_name":"shell","command":"vitest run"}`, true},
		{"terminal top-level fallback", `{"tool_name":"terminal","tool_input":{"cmd":" "},"command":"jest --coverage"}`, true},
		{"shell_command blank command fallback", `{"tool_name":"shell_command","tool_input":{"command":" ","cmd":"pnpm test"}}`, true},
		{"prefer nested command", `{"tool_name":"Bash","tool_input":{"command":"pnpm typecheck","cmd":"pnpm test"},"command":"pnpm test"}`, false},
		{"prefer nested cmd", `{"tool_name":"exec_command","tool_input":{"cmd":"pnpm typecheck"},"command":"pnpm test"}`, false},
		{"non-shell tool", `{"tool_name":"Write","tool_input":{"command":"pnpm test"},"command":"vitest run"}`, false},
		{"MCP tool with shell in name", `{"tool_name":"mcp__filesystem__read_shell_notes","command":"pnpm test"}`, false},
		{"missing tool name", `{"command":"pnpm test"}`, false},
		{"missing command", `{"tool_name":"Bash","tool_input":{}}`, false},
		{"command is not a string", `{"tool_name":"Bash","tool_input":{"command":["pnpm","test"]}}`, false},
		{"malformed JSON", `{"tool_name":"Bash","command":"pnpm test"`, false},
		{"empty input", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertPreToolUse(t, strings.NewReader(tt.input), tt.deny)
		})
	}
}

func TestPreToolUseTestCommands(t *testing.T) {
	t.Setenv("JTAO_SOLO_TASK_NODE", "1")
	t.Setenv("JTAO_SOLO_NODE_KIND", "task")
	t.Setenv("JTAO_DISABLE_VERIFY_FUSE", "")
	for _, tt := range []struct {
		command string
		deny    bool
	}{
		{`pnpm test`, true},
		{`pnpm run test`, true},
		{`pnpm test:coverage`, true},
		{`vp test`, true},
		{`vp run verify`, true},
		{`vp run test:unit`, true},
		{`go test -race ./...`, true},
		{`cargo test --workspace`, true},
		{`pytest -q`, true},
		{`node --test`, true},
		{`go test -run TestOne`, false},
		{`pytest test_one.py`, false},
		{`node --test foo.test.js`, false},
		{`vp test foo.test.js`, false},
		{`pnpm run test:coverage`, true},
		{`npm test`, true},
		{`npm run test`, true},
		{`yarn test`, true},
		{`yarn run test`, true},
		{`pnpm --silent test -- --reporter=dot`, true},
		{`vitest run`, true},
		{`vitest --run`, true},
		{`vitest run --coverage=false`, true},
		{`vitest --coverage`, true},
		{`vitest --coverage.enabled`, true},
		{`pnpm exec vitest --coverage=true`, true},
		{`pnpm vitest run`, true},
		{`jest --coverage`, true},
		{`npx --no-install jest --coverage`, true},
		{`npm exec -- vitest run`, true},
		{`yarn dlx vitest run`, true},
		{`./node_modules/.bin/vitest run`, true},
		{`CI=1 vitest run`, true},
		{`env CI=1 pnpm test`, true},
		{`cd web && pnpm test`, true},
		{"cd web\n  pnpm \\\n  'test'", true},
		{`pnpm test tests/unit/foo.ts && npm test`, true},
		{`pnpm test | tee tests/output.log`, true},
		{`pnpm test > tests/output.log 2>&1`, true},
		{`pnpm test # tests/unit/foo.ts`, true},
		{`vitest run --config tests/vitest.config.ts --exclude tests/exclude.test.ts`, true},
		{`vitest run tests/`, true},
		{`vitest run '**/*.test.ts'`, true},
		{`vitest run -t`, true},
		{`jest --coverage --testNamePattern=`, true},
		{`pnpm test -- -t ''`, true},
		{`pnpm test -t --run`, true},
		{`pnpm test -- tests/unit/foo.ts`, false},
		{`pnpm run test src/foo.test.ts`, false},
		{`pnpm test:coverage src/foo.spec.ts`, false},
		{`pnpm run test:coverage -- -t "adds a row"`, false},
		{`npm test -- "/repo with spaces/tests/foo.ts"`, false},
		{`npm test -- --testNamePattern="adds a row"`, false},
		{`yarn test --testNamePattern "matches | delimiter"`, false},
		{`yarn run test -t=foo`, false},
		{`vitest run -t login`, false},
		{`vitest run ./tests/unit/foo.ts:19`, false},
		{`vitest --run src/foo.spec.ts`, false},
		{`vitest run src/my\ test.spec.ts`, false},
		{`pnpm exec vitest --coverage 'src/foo.test.ts'`, false},
		{`jest --coverage --runInBand src/__tests__/foo.ts`, false},
		{`npx jest --coverage -t regex`, false},
		{`jest --coverage=false`, false},
		{`jest --coverage false`, false},
		{`jest`, false},
		{`vitest`, false},
		{`vitest run --help`, false},
		{`cd web && pnpm test src/foo.test.ts && pnpm exec tsc --noEmit`, false},
		{`pnpm test "$TEST_FILE"`, false},
		{`pnpm typecheck`, false},
		{`yarn tsc --noEmit`, false},
		{`pnpm exec eslint src/foo.ts`, false},
		{`npm run build`, false},
		{`pnpm run test:e2e`, false},
		{`echo "pnpm test; vitest run"`, false},
		{`rg 'jest --coverage' docs`, false},
		{`printf '%s\n' "$(echo pnpm test)"`, false},
		{"cat <<'EOF'\npnpm test\nEOF", false},
		{"# pnpm test\npnpm typecheck", false},
	} {
		t.Run(tt.command, func(t *testing.T) {
			input, err := json.Marshal(map[string]any{
				"tool_name":  "Bash",
				"tool_input": map[string]string{"command": tt.command},
			})
			if err != nil {
				t.Fatal(err)
			}
			assertPreToolUse(t, strings.NewReader(string(input)), tt.deny)
		})
	}
}

func assertPreToolUse(t *testing.T, input *strings.Reader, deny bool) {
	t.Helper()
	out, err := HandlePreToolUse(input)
	if err != nil {
		t.Fatal(err)
	}
	if !deny {
		if string(out) != "{}\n" {
			t.Fatalf("expected silent allow, got %s", out)
		}
		return
	}
	var result struct {
		Output struct {
			Event    string `json:"hookEventName"`
			Decision string `json:"permissionDecision"`
			Reason   string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatal(err)
	}
	if result.Output.Event != "PreToolUse" || result.Output.Decision != "deny" {
		t.Fatalf("expected PreToolUse deny, got %s", out)
	}
	for _, guidance := range []string{"specific test file", "-t/--testNamePattern", "Stop Hook", "final verify node"} {
		if !strings.Contains(result.Output.Reason, guidance) {
			t.Fatalf("deny reason missing %q: %q", guidance, result.Output.Reason)
		}
	}
}

func TestHookSurfacesBackgroundRunStatus(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	mem := memory.NewService()
	defer mem.Close()
	wf := workflow.NewService()
	defer wf.Close()

	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-bg",
		Title:         "Background feature",
		SetActive:     true,
		Nodes:         []workflow.TaskNode{{ID: "n1", Title: "Build"}},
	}); err != nil {
		t.Fatal(err)
	}
	db, err := wf.DB(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	// Insert a running row with no lease -> should be surfaced as orphaned so operator can resume.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO runs (
			id, work_item_id, mode, provider, status, current_iteration, max_iterations,
			worktree_json, pacing_json, backoff_json, stop_requested, stop_reason, summary_text,
			created_at, updated_at
		) VALUES (?, ?, 'solo', 'codex', 'running', 2, 10, 'null', '{}', '{}', 0, '', 'running step 2', ?, ?)
	`, "run:solo:orphan", "wi-bg", now, now); err != nil {
		t.Fatal(err)
	}

	outStart, err := HandleSessionStart(ctx, mem, wf, ws, []byte(`{}`))
	if err != nil || !strings.Contains(string(outStart), "Background jtao Run (orphaned)") || !strings.Contains(string(outStart), "run:solo:orphan") {
		t.Fatalf("expected orphaned background run surfaced on SessionStart, got err=%v out=%s", err, string(outStart))
	}

	// Mark run as recently done -> surfaced on both SessionStart and UserPromptSubmit.
	if _, err := db.ExecContext(ctx, `UPDATE runs SET status = 'done', summary_text = 'all 3 nodes passed', updated_at = ? WHERE id = ?`, now, "run:solo:orphan"); err != nil {
		t.Fatal(err)
	}
	outPrompt, err := HandleUserPromptSubmit(ctx, mem, wf, ws, []byte(`{"prompt":"检查一下状态","client":"codex"}`))
	if err != nil || !strings.Contains(string(outPrompt), "Background jtao Run (done)") || !strings.Contains(string(outPrompt), "all 3 nodes passed") {
		t.Fatalf("expected done background run surfaced on UserPromptSubmit, got err=%v out=%s", err, string(outPrompt))
	}
}

func TestAGYHooksInjectStepsZeroPollutionAndPromptDedup(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	mem := memory.NewService()
	defer mem.Close()
	wf := workflow.NewService()
	defer wf.Close()

	// 1. Uninitialized workspace returns {} silently and creates zero .jtao/ files.
	untouchedPayload, _ := json.Marshal(map[string]any{
		"conversationId": "conv-agy-untouched",
		"workspacePaths": []string{ws},
		"lastUserInput":  "hello",
		"hookEventName":  "PreInvocation",
		"cwd":            ws,
		"invocationNum":  1,
	})
	outEmpty, err := HandleAGYPreInvocation(ctx, mem, wf, untouchedPayload)
	if err != nil || strings.TrimSpace(string(outEmpty)) != "{}" {
		t.Fatalf("expected silent {} on untouched workspace, got err=%v out=%s", err, string(outEmpty))
	}
	if _, err := os.Stat(filepath.Join(ws, ".jtao")); !os.IsNotExist(err) {
		t.Fatalf("AGY hook must not pollute uninitialized workspace")
	}

	// 2. Seed pinned rule + memo -> SessionStart and PreInvocation emit Antigravity injectSteps.systemMessage.
	if _, err := mem.PinAppend(ctx, ws, "default", "- Always run race tests."); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.WriteMemo(ctx, memory.WriteMemoInput{
		WorkspaceRoot: ws,
		Text:          "Antigravity 插件必须把 hooks.json 放在插件根目录",
	}); err != nil {
		t.Fatal(err)
	}

	startPayload, _ := json.Marshal(map[string]any{
		"conversationId": "conv-agy-1",
		"workspacePaths": []string{ws},
		"hookEventName":  "SessionStart",
		"cwd":            "/Users/demo/.gemini/config/plugins/jtao", // plugin dir must fall back to workspacePaths[0]
	})
	outStart, err := HandleAGYSessionStart(ctx, mem, wf, startPayload)
	if err != nil {
		t.Fatalf("HandleAGYSessionStart failed: %v", err)
	}
	var startDoc struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(outStart, &startDoc); err != nil || len(startDoc.InjectSteps) != 1 || !strings.Contains(startDoc.InjectSteps[0].SystemMessage.SystemMessage, "Always run race tests.") {
		t.Fatalf("unexpected AGY SessionStart output: %s", string(outStart))
	}

	// 3. PreInvocation fires once for a user prompt, then deduplicates tool-loop calls with identical lastUserInput.
	convID := "conv-agy-dedup-" + time.Now().Format("150405.000000")
	prePayload1, _ := json.Marshal(map[string]any{
		"conversationId": convID,
		"workspacePaths": []string{ws},
		"lastUserInput":  "hooks.json 放哪里？",
		"hookEventName":  "PreInvocation",
		"cwd":            ws,
		"invocationNum":  1,
	})
	outPre1, err := HandleAGYPreInvocation(ctx, mem, wf, prePayload1)
	if err != nil || !strings.Contains(string(outPre1), "injectSteps") || !strings.Contains(string(outPre1), "hooks.json") {
		t.Fatalf("expected AGY PreInvocation injectSteps hit on first call, got err=%v out=%s", err, string(outPre1))
	}

	// Second model call within the same tool loop (identical lastUserInput) -> silent {}.
	prePayload2, _ := json.Marshal(map[string]any{
		"conversationId": convID,
		"workspacePaths": []string{ws},
		"lastUserInput":  "hooks.json 放哪里？",
		"hookEventName":  "PreInvocation",
		"cwd":            ws,
		"invocationNum":  2,
	})
	outPre2, err := HandleAGYPreInvocation(ctx, mem, wf, prePayload2)
	if err != nil || strings.TrimSpace(string(outPre2)) != "{}" {
		t.Fatalf("expected deduplicated silent {} on second invocation of same prompt, got err=%v out=%s", err, string(outPre2))
	}

	// New user prompt in the same conversation -> fires again cleanly.
	prePayload3, _ := json.Marshal(map[string]any{
		"conversationId": convID,
		"workspacePaths": []string{ws},
		"lastUserInput":  "再查一下 Antigravity hooks.json 根目录要求",
		"hookEventName":  "PreInvocation",
		"cwd":            ws,
		"invocationNum":  3,
	})
	outPre3, err := HandleAGYPreInvocation(ctx, mem, wf, prePayload3)
	if err != nil || !strings.Contains(string(outPre3), "injectSteps") {
		t.Fatalf("expected new user prompt to re-trigger AGY PreInvocation, got err=%v out=%s", err, string(outPre3))
	}
}
