package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/configfile"
)

func TestExecutionEnvNodeOldSpaceLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		options  string
		override string
		want     string
	}{
		{name: "configured limit", want: "--max-old-space-size=1024"},
		{name: "append", options: "--trace-warnings  ", want: "--trace-warnings   --max-old-space-size=1024"},
		{name: "environment priority", override: " 768 ", want: "--max-old-space-size=768"},
		{name: "environment disables limit", options: "--no-warnings", override: "0", want: "--no-warnings"},
		{name: "invalid environment falls back", override: "invalid", want: "--max-old-space-size=1024"},
		{
			name:     "existing equals form wins",
			options:  "--max-old-space-size=2048 --no-warnings",
			override: "768",
			want:     "--max-old-space-size=2048 --no-warnings",
		},
		{name: "existing separate value", options: "--max-old-space-size 2048", want: "--max-old-space-size 2048"},
		{name: "existing quoted option", options: `"--max_old_space_size=2048"`, want: `"--max_old_space_size=2048"`},
		{
			name:    "flag name inside a quoted value",
			options: `--require "dir \"a\" --max-old-space-size=2048.cjs"`,
			want:    `--require "dir \"a\" --max-old-space-size=2048.cjs" --max-old-space-size=1024`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := []string{"PATH=/usr/bin:/bin", "NODE_OPTIONS=" + tc.options, "JTAO_NODE_MAX_OLD_SPACE_MB=" + tc.override}
			env := buildExecutionEnv(base, configfile.ExecutionConfig{NodeMaxOldSpaceMB: 1024})
			if got := envLookup(env, "NODE_OPTIONS"); got != tc.want {
				t.Fatalf("NODE_OPTIONS = %q, want %q", got, tc.want)
			}
			if envLookup(base, "NODE_OPTIONS") != tc.options {
				t.Fatal("changed the caller's environment")
			}
		})
	}
}

func TestExecutionGuardrailsReachAgentAndReceiptProcesses(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	t.Setenv("JTAO_CONFIG_PATH", path)
	t.Setenv("JTAO_NODE_MAX_OLD_SPACE_MB", "")
	t.Setenv("JTAO_CODEX_DISABLE_MCPS", "")
	t.Setenv("NODE_OPTIONS", "--trace-warnings")
	t.Setenv("JTAO_TEST_EXPLICIT_ENV", "from-process")
	t.Setenv("JTAO_TEST_EMPTY_ENV", "")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	config := `{"execution":{"nodeMaxOldSpaceMB":640,"childEnv":{
		"NODE_OPTIONS":"--no-warnings",
		"JTAO_TEST_DEFAULT_ENV":"fallback",
		"JTAO_TEST_EXPLICIT_ENV":"should-not-replace",
		"JTAO_TEST_EMPTY_ENV":"should-not-replace"
	}}}`
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
printf '%s|%s|%s|%s\n' "$NODE_OPTIONS" "${JTAO_TEST_DEFAULT_ENV-unset}" "${JTAO_TEST_EXPLICIT_ENV-unset}" "${JTAO_TEST_EMPTY_ENV-unset}"
`
	const want = "--trace-warnings --max-old-space-size=640|fallback|from-process|"
	for _, agent := range []AgentRunner{CodexRunner{}, ClaudeRunner{}} {
		if err := os.WriteFile(filepath.Join(dir, agent.ID()), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		res, err := agent.RunTurn(t.Context(), RunTurnInput{WorkspaceRoot: dir, UserPrompt: "hello"})
		if err != nil || res.ExitCode != 0 || res.RawOutput != want {
			t.Fatalf("%s output = %q, exit = %d, err = %v, want %q", agent.ID(), res.RawOutput, res.ExitCode, err, want)
		}
	}

	out, err := (ReceiptExecutor{}).RunAndRecord(t.Context(), ReceiptExecInput{
		WorkspaceRoot: dir,
		Command:       "sh",
		Args:          []string{"-c", script},
		Env:           append(os.Environ(), "JTAO_TEST_EXPLICIT_ENV=from-caller", "JTAO_NODE_MAX_OLD_SPACE_MB=768"),
	})
	const wantReceipt = "--trace-warnings --max-old-space-size=768|fallback|from-caller|"
	if err != nil || out.Record.ExitCode != 0 || strings.TrimSpace(out.Result.Stdout) != wantReceipt {
		t.Fatalf("receipt output = %q, exit = %d, err = %v, want %q", out.Result.Stdout, out.Record.ExitCode, err, wantReceipt)
	}
	if got := os.Getenv("NODE_OPTIONS"); got != "--trace-warnings" {
		t.Fatalf("runner mutated the process NODE_OPTIONS to %q", got)
	}
}

func TestExecProcessGroupTimeoutKillsSubtreeCleanly(t *testing.T) {
	ctx := context.Background()
	// Spawn a shell that spawns a sleeping child; timeout must terminate the entire process group.
	res := ExecProcessGroup(ctx, "sh", []string{"-c", "sleep 30 & wait"}, t.TempDir(), nil, 250*time.Millisecond)
	if !res.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", res)
	}
	if res.TreeAlive {
		t.Fatalf("expected TreeAlive=false after process group kill, got %+v", res)
	}
}

func TestReceiptExecutorRunsAndRecords(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()

	var captured ReceiptRecord
	exec := ReceiptExecutor{
		Sink: func(_ context.Context, _ string, rec ReceiptRecord) (string, error) {
			captured = rec
			return "receipt:test-1", nil
		},
	}

	out, err := exec.RunAndRecord(ctx, ReceiptExecInput{
		WorkspaceRoot: ws,
		ExecutionCwd:  ws,
		WorkItemID:    "wi-1",
		NodeID:        "node-a",
		Command:       "sh",
		Args:          []string{"-c", "echo verified-ok"},
	})
	if err != nil {
		t.Fatalf("RunAndRecord failed: %v", err)
	}
	if out.ReceiptID != "receipt:test-1" || captured.ExitCode != 0 || captured.StdoutSHA256 == "" {
		t.Fatalf("unexpected receipt output: %+v captured=%+v", out, captured)
	}
}

func TestReceiptEnvOverridesAreScopedToVerification(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("JTAO_CONFIG_PATH", filepath.Join(dir, "config.json"))
	t.Setenv("JTAO_PARENT", "inherited")
	t.Setenv("JTAO_OVERRIDE", "parent")
	t.Setenv("JTAO_EMPTY", "nonempty")
	in := ReceiptExecInput{
		WorkspaceRoot: dir,
		Command:       "sh",
		Args:          []string{"-c", `printf '%s|%s|%s' "$JTAO_PARENT" "$JTAO_OVERRIDE" "${JTAO_EMPTY-unset}"`},
		Env:           []string{"JTAO_EMPTY=", "JTAO_OVERRIDE=literal *?=value"},
	}
	executor := ReceiptExecutor{}
	first, err := executor.RunAndRecord(t.Context(), in)
	if err != nil || first.Record.EnvSHA256 == "" || first.Result.Stdout != "inherited|literal *?=value|" {
		t.Fatalf("unexpected verification result: %+v, %v", first, err)
	}
	t.Setenv("JTAO_PARENT", "changed")
	slices.Reverse(in.Env)
	second, err := executor.RunAndRecord(t.Context(), in)
	if err != nil || second.Record.EnvSHA256 != first.Record.EnvSHA256 || second.Result.Stdout != "changed|literal *?=value|" {
		t.Fatalf("inherited values affected env digest: %+v, %v", second, err)
	}
	in.Env = nil
	legacy, err := executor.RunAndRecord(t.Context(), in)
	if err != nil || legacy.Record.EnvSHA256 != "" || legacy.Result.Stdout != "changed|parent|nonempty" {
		t.Fatalf("overrides leaked into next command: %+v, %v", legacy, err)
	}
}

func TestReceiptExecutorReadOnlyDeniesWrites(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("exercises the native macOS sandbox")
	}
	ws := t.TempDir()
	command := []string{"-c", "echo attempted > write-probe"}
	out, err := (ReceiptExecutor{}).RunAndRecord(t.Context(), ReceiptExecInput{
		WorkspaceRoot: ws,
		Command:       "sh",
		Args:          command,
		ReadOnly:      true,
	})
	if err != nil || out.Record.ExitCode == 0 || out.Record.ExecError != "" {
		t.Fatalf("read-only verification should execute and fail on the write: %+v, %v", out, err)
	}
	if !strings.Contains(out.Record.OutputExcerpt, "write-probe") ||
		out.Record.Command != "sh" || !slices.Equal(out.Record.Args, command) {
		t.Fatalf("unexpected verification receipt: %+v", out.Record)
	}
	if _, err := os.Stat(filepath.Join(ws, "write-probe")); !os.IsNotExist(err) {
		t.Fatalf("verification wrote to the workspace: %v", err)
	}
}

func TestWorktreeLifecyclePreserveAndCleanup(t *testing.T) {
	t.Setenv("JTAO_WORKTREE_ROOT", t.TempDir())
	repo := initTempGitRepo(t)
	mgr := WorktreeManager{}

	// 1. Clean worktree with status=done should be automatically cleaned up.
	wtClean, err := mgr.Prepare(repo, "run-clean", "HEAD")
	if err != nil {
		t.Fatalf("Prepare clean failed: %v", err)
	}
	finalClean, err := mgr.FinalizeWithOptions(repo, wtClean, WorktreeCleanupOptions{Status: "done", AllowNoOutput: true})
	if err != nil {
		t.Fatalf("Finalize clean failed: %v", err)
	}
	if finalClean.Preserved || finalClean.Path != "" {
		t.Fatalf("expected clean worktree removed, got %+v", finalClean)
	}

	// 2. Dirty worktree must be preserved for inspection/resume.
	wtDirty, err := mgr.Prepare(repo, "run-dirty", "HEAD")
	if err != nil {
		t.Fatalf("Prepare dirty failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtDirty.Path, "change.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write change failed: %v", err)
	}
	changes, err := mgr.DetectChanges(wtDirty)
	if err != nil || !changes.Changed || len(changes.Files) != 1 {
		t.Fatalf("expected detected change, got err=%v changes=%+v", err, changes)
	}
	finalDirty, err := mgr.FinalizeWithOptions(repo, wtDirty, WorktreeCleanupOptions{Status: "done", AllowNoOutput: true})
	if err != nil {
		t.Fatalf("Finalize dirty failed: %v", err)
	}
	if !finalDirty.Preserved || finalDirty.Path == "" {
		t.Fatalf("expected dirty worktree preserved, got %+v", finalDirty)
	}
	// The legacy force argument must not override local edits.
	finalDirty.Integrated = true
	retry, err := mgr.FinalizeWithOptions(repo, finalDirty, WorktreeCleanupOptions{Status: "done"})
	if err != nil || !retry.Preserved || retry.CleanupReason != "changes-detected" {
		t.Fatalf("unsafe cleanup of dirty worktree: %+v, %v", retry, err)
	}
	assertIntegrationTestFile(t, wtDirty.Path, "change.txt", "hello")
}

func TestExtractJSONObject(t *testing.T) {
	fenced := "Here is my report:\n```json\n{\"outcome\":\"success\",\"summary\":\"done\"}\n```\n"
	obj := ExtractJSONObject(fenced)
	if obj == nil || obj["outcome"] != "success" {
		t.Fatalf("expected parsed JSON from fenced block, got %+v", obj)
	}
}

func TestResolveBinaryAndAugmentedEnvFallback(t *testing.T) {
	fakeHome := t.TempDir()
	binDir := filepath.Join(fakeHome, ".vite-plus", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(binDir, "jtao-fake-cli")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", fakeHome)
	t.Setenv("PATH", "/usr/bin:/bin")

	resolved, err := ResolveBinary("jtao-fake-cli")
	if err != nil {
		t.Fatalf("expected fallback resolution in ~/.vite-plus/bin, got err=%v", err)
	}
	if resolved != fakeBin {
		t.Fatalf("expected %s, got %s", fakeBin, resolved)
	}

	env := BuildAugmentedEnv([]string{"PATH=/usr/bin:/bin"}, binDir)
	found := false
	for _, kv := range env {
		if kv == "PATH=/usr/bin:/bin:"+binDir || (len(kv) > 5 && kv[:5] == "PATH=" && filepath.SplitList(kv[5:])[2] == binDir) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected augmented PATH to include %s, got %v", binDir, env)
	}
}

func TestReceiptExecutorResolvesCargoFromHomeFallbackAndPreservesPathPriority(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	fakeHome := t.TempDir()
	cargoDir := filepath.Join(fakeHome, ".cargo", "bin")
	fnmDir := filepath.Join(fakeHome, ".fnm", "current", "bin")
	for _, dir := range []string{cargoDir, fnmDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fakeCargo := filepath.Join(cargoDir, "cargo")
	if err := os.WriteFile(fakeCargo, []byte("#!/bin/sh\necho cargo-from-home\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", fakeHome)
	t.Setenv("PATH", "/usr/bin:/bin")

	var captured ReceiptRecord
	exec := ReceiptExecutor{
		Sink: func(_ context.Context, _ string, rec ReceiptRecord) (string, error) {
			captured = rec
			return "receipt:cargo-home", nil
		},
	}

	out, err := exec.RunAndRecord(ctx, ReceiptExecInput{
		WorkspaceRoot: ws,
		ExecutionCwd:  ws,
		WorkItemID:    "wi-cargo",
		NodeID:        "n1",
		Command:       "cargo",
		Args:          []string{"--version"},
	})
	if err != nil {
		t.Fatalf("RunAndRecord failed: %v", err)
	}
	if out.Record.ExitCode != 0 || captured.ExecError != "" || !strings.Contains(captured.OutputExcerpt, "cargo-from-home") {
		t.Fatalf("expected cargo resolved from $HOME/.cargo/bin with exit 0, got rec=%+v", captured)
	}

	// Original PATH priority must win over fallback dirs and stay deduplicated.
	customDir := t.TempDir()
	customCargo := filepath.Join(customDir, "cargo")
	if err := os.WriteFile(customCargo, []byte("#!/bin/sh\necho cargo-from-custom\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	outCustom, err := exec.RunAndRecord(ctx, ReceiptExecInput{
		WorkspaceRoot: ws,
		ExecutionCwd:  ws,
		Command:       "cargo",
		Env:           []string{"HOME=" + fakeHome, "PATH=" + customDir + ":/usr/bin:/bin:" + cargoDir},
	})
	if err != nil {
		t.Fatalf("RunAndRecord custom PATH failed: %v", err)
	}
	if outCustom.Record.ExitCode != 0 || !strings.Contains(outCustom.Record.OutputExcerpt, "cargo-from-custom") {
		t.Fatalf("expected existing PATH entry to take precedence over fallback, got %+v", outCustom.Record)
	}

	aug := BuildAugmentedEnv([]string{"HOME=" + fakeHome, "PATH=/usr/bin:/bin:" + cargoDir}, "")
	pathVal := envLookup(aug, "PATH")
	parts := filepath.SplitList(pathVal)
	if len(parts) < 4 || parts[0] != "/usr/bin" || parts[1] != "/bin" || parts[2] != cargoDir {
		t.Fatalf("expected original PATH prefix preserved, got %v", parts)
	}
	cargoCount := 0
	for _, p := range parts {
		if p == cargoDir {
			cargoCount++
		}
	}
	if cargoCount != 1 {
		t.Fatalf("expected %s deduplicated in PATH, got %v", cargoDir, parts)
	}
	if !slices.Contains(parts, fnmDir) {
		t.Fatalf("expected %s appended to PATH, got %v", fnmDir, parts)
	}
}

func TestReceiptExecutorRecordsStartupErrors(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("PATH", "/usr/bin:/bin")

	var captured ReceiptRecord
	exec := ReceiptExecutor{
		Sink: func(_ context.Context, _ string, rec ReceiptRecord) (string, error) {
			captured = rec
			return "receipt:err-1", nil
		},
	}

	// 1. Command not found in PATH.
	outMissing, err := exec.RunAndRecord(ctx, ReceiptExecInput{
		WorkspaceRoot: ws,
		ExecutionCwd:  ws,
		Command:       "jtao-definitely-missing-cmd",
		Args:          []string{"test"},
	})
	if err != nil {
		t.Fatalf("RunAndRecord should persist failed receipt without error, got %v", err)
	}
	if outMissing.Record.ExitCode != -1 || !outMissing.Result.StartFailed {
		t.Fatalf("expected exitCode=-1 and StartFailed=true, got rec=%+v res=%+v", outMissing.Record, outMissing.Result)
	}
	if !strings.Contains(captured.ExecError, "not found") || !strings.Contains(captured.ExecError, "jtao-definitely-missing-cmd") {
		t.Fatalf("expected ExecError to report command not found, got %q", captured.ExecError)
	}
	if !strings.Contains(captured.OutputExcerpt, "not found") || captured.StderrSHA256 == hashText("") {
		t.Fatalf("expected non-empty error excerpt and stderr hash, got excerpt=%q sha=%q", captured.OutputExcerpt, captured.StderrSHA256)
	}

	// 2. Nonexistent working directory.
	missingCwd := filepath.Join(ws, "does-not-exist")
	outCwd, err := exec.RunAndRecord(ctx, ReceiptExecInput{
		WorkspaceRoot: ws,
		ExecutionCwd:  missingCwd,
		Command:       "sh",
		Args:          []string{"-c", "echo hi"},
	})
	if err != nil {
		t.Fatalf("RunAndRecord missing cwd failed: %v", err)
	}
	if outCwd.Record.ExitCode != -1 || !strings.Contains(outCwd.Record.ExecError, "working directory") {
		t.Fatalf("expected working directory error, got %+v", outCwd.Record)
	}

	// 3. Non-executable file (permission denied).
	noExec := filepath.Join(ws, "not-exec.sh")
	if err := os.WriteFile(noExec, []byte("#!/bin/sh\necho hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outPerm, err := exec.RunAndRecord(ctx, ReceiptExecInput{
		WorkspaceRoot: ws,
		ExecutionCwd:  ws,
		Command:       noExec,
	})
	if err != nil {
		t.Fatalf("RunAndRecord permission denied failed: %v", err)
	}
	if outPerm.Record.ExitCode != -1 || !strings.Contains(outPerm.Record.ExecError, "permission denied") {
		t.Fatalf("expected permission denied error, got %+v", outPerm.Record)
	}
}

func TestCodexRunnerUsesSandboxFlagAndIgnoresErrorJSONOnNonZeroExit(t *testing.T) {
	binDir := t.TempDir()
	fakeCodex := filepath.Join(binDir, "codex")
	script := `#!/bin/sh
out=""
prev=""
for arg in "$@"; do
  if [ "$arg" = "--full-auto" ]; then
    echo "error: unexpected argument '--full-auto' found" >&2
    exit 2
  fi
  if [ "$prev" = "--output-last-message" ]; then
    out="$arg"
  fi
  prev="$arg"
done
if [ "${FAKE_CODEX_FAIL:-0}" = "1" ]; then
  echo 'ERROR: {"error":{"message":"invalid_json_schema"},"status":400}' >&2
  exit 1
fi
printf '{"outcome":"success","summary":"ok","selfReport":{"progressMade":true}}' > "$out"
`
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("JTAO_CODEX_SANDBOX", "")
	t.Setenv("JTAO_CODEX_FAST", "")
	ws := t.TempDir()

	res, err := (CodexRunner{}).RunTurn(context.Background(), RunTurnInput{
		WorkspaceRoot: ws,
		ExecutionCwd:  ws,
		UserPrompt:    "hello",
		OutputSchema:  []byte(`{"type":"object"}`),
	})
	if err != nil {
		t.Fatalf("RunTurn returned error: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("expected exit 0, got %d (raw=%q)", res.ExitCode, res.RawOutput)
	}
	if slices.Contains(res.Args, "--full-auto") {
		t.Fatalf("did not expect deprecated --full-auto in args: %v", res.Args)
	}
	sandboxIdx := slices.Index(res.Args, "--sandbox")
	if sandboxIdx < 0 || sandboxIdx+1 >= len(res.Args) || res.Args[sandboxIdx+1] != "workspace-write" {
		t.Fatalf("expected --sandbox workspace-write fallback when config.toml has no sandbox_mode: %v", res.Args)
	}
	if res.ParsedJSON == nil || res.ParsedJSON["outcome"] != "success" {
		t.Fatalf("expected parsed JSON from --output-last-message, got %+v", res.ParsedJSON)
	}

	// When user config.toml declares top-level sandbox_mode, jtao must respect it instead of overriding.
	configuredCodexHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(configuredCodexHome, "config.toml"), []byte("approval_policy = \"never\"\nsandbox_mode = \"danger-full-access\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resRespect, err := (CodexRunner{}).RunTurn(context.Background(), RunTurnInput{
		WorkspaceRoot: ws,
		ExecutionCwd:  ws,
		UserPrompt:    "hello",
		Env:           append(os.Environ(), "CODEX_HOME="+configuredCodexHome),
	})
	if err != nil {
		t.Fatalf("RunTurn with configured config.toml error: %v", err)
	}
	if slices.Contains(resRespect.Args, "--sandbox") {
		t.Fatalf("expected --sandbox omitted when user config.toml sets sandbox_mode, got %v", resRespect.Args)
	}

	failRes, err := (CodexRunner{}).RunTurn(context.Background(), RunTurnInput{
		WorkspaceRoot: ws,
		ExecutionCwd:  ws,
		UserPrompt:    "hello",
		Env:           append(os.Environ(), "FAKE_CODEX_FAIL=1"),
	})
	if err != nil {
		t.Fatalf("RunTurn failure path returned error: %v", err)
	}
	if failRes.ExitCode != 1 {
		t.Fatalf("expected exit 1, got %d", failRes.ExitCode)
	}
	if failRes.ParsedJSON != nil {
		t.Fatalf("non-zero exit must not parse stderr error JSON as turn result: %+v", failRes.ParsedJSON)
	}
	if !strings.Contains(failRes.RawOutput, "invalid_json_schema") {
		t.Fatalf("expected stderr detail preserved in RawOutput, got %q", failRes.RawOutput)
	}
	if !strings.Contains(failRes.ErrorExcerpt, "invalid_json_schema") {
		t.Fatalf("expected ErrorExcerpt to preserve stderr detail, got %q", failRes.ErrorExcerpt)
	}
}

func TestCodexRunnerDisablesFastModeByDefault(t *testing.T) {
	binDir := t.TempDir()
	fakeCodex := filepath.Join(binDir, "codex")
	script := `#!/bin/sh
out=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "--output-last-message" ]; then
    out="$arg"
  fi
  prev="$arg"
done
printf '{"outcome":"success","summary":"ok","selfReport":{"progressMade":true}}' > "$out"
`
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("JTAO_CODEX_FAST", "")
	ws := t.TempDir()

	hasDisableFastMode := func(args []string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "--disable" && args[i+1] == "fast_mode" {
				return true
			}
		}
		return false
	}

	resDefault, err := (CodexRunner{}).RunTurn(context.Background(), RunTurnInput{
		WorkspaceRoot: ws,
		ExecutionCwd:  ws,
		UserPrompt:    "hello",
	})
	if err != nil {
		t.Fatalf("default RunTurn error: %v", err)
	}
	if !hasDisableFastMode(resDefault.Args) {
		t.Fatalf("expected --disable fast_mode by default, got %v", resDefault.Args)
	}

	for _, envVal := range []string{"1", "inherit"} {
		resEnv, err := (CodexRunner{}).RunTurn(context.Background(), RunTurnInput{
			WorkspaceRoot: ws,
			ExecutionCwd:  ws,
			UserPrompt:    "hello",
			Env:           append(os.Environ(), "JTAO_CODEX_FAST="+envVal),
		})
		if err != nil {
			t.Fatalf("RunTurn with JTAO_CODEX_FAST=%s error: %v", envVal, err)
		}
		if hasDisableFastMode(resEnv.Args) {
			t.Fatalf("did not expect --disable fast_mode when JTAO_CODEX_FAST=%s: %v", envVal, resEnv.Args)
		}
	}

	for _, extraArgs := range [][]string{
		{"--enable", "fast_mode"},
		{"-c", `service_tier="priority"`},
	} {
		resExtra, err := (CodexRunner{}).RunTurn(context.Background(), RunTurnInput{
			WorkspaceRoot: ws,
			ExecutionCwd:  ws,
			UserPrompt:    "hello",
			ExtraArgs:     extraArgs,
		})
		if err != nil {
			t.Fatalf("RunTurn with ExtraArgs=%v error: %v", extraArgs, err)
		}
		if hasDisableFastMode(resExtra.Args) {
			t.Fatalf("did not expect --disable fast_mode when ExtraArgs=%v: %v", extraArgs, resExtra.Args)
		}
	}
}

func TestCodexRunnerDisablesConfiguredMCPServers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jtao.json")
	if err := os.WriteFile(path, []byte(`{"execution":{"codexDisableMcpServers":["from_config","keep","service.with.dot"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	codexConfigPath := filepath.Join(dir, "config.toml")
	originalConfig := "[mcp_servers.from_config]\ncommand = \"demo\"\n"
	if err := os.WriteFile(codexConfigPath, []byte(originalConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JTAO_CONFIG_PATH", path)
	t.Setenv("JTAO_CODEX_DISABLE_MCPS", " ,  from_env , keep , from_config, from_env,")
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	extra := "--config=mcp_servers.keep.enabled=true"
	res, err := (CodexRunner{}).RunTurn(t.Context(), RunTurnInput{
		WorkspaceRoot: dir,
		UserPrompt:    "hello",
		ExtraArgs:     []string{extra},
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Codex failed: %+v, %v", res, err)
	}
	args := strings.Split(res.RawOutput, "\n")
	want := []string{
		"-c", `mcp_servers={"service.with.dot"={enabled=false}}`,
		"-c", "mcp_servers.from_config.enabled=false",
		"-c", "mcp_servers.from_env.enabled=false",
		extra, "hello",
	}
	if start := slices.Index(args, "-c"); start == -1 || !slices.Equal(args[start:], want) {
		t.Fatalf("Codex argv = %q, want suffix %q", args, want)
	}
	config, err := os.ReadFile(codexConfigPath)
	if err != nil || string(config) != originalConfig {
		t.Fatalf("Codex config changed: %q, %v", config, err)
	}
}

func TestCodexMCPDisableArgsRespectExplicitConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "short flag", args: []string{"-c", "mcp_servers.demo.enabled=true"}, want: []string{"-c", "mcp_servers.demo-extra.enabled=false"}},
		{name: "long flag", args: []string{"--config", "mcp_servers.demo.command=custom"}, want: []string{"-c", "mcp_servers.demo-extra.enabled=false"}},
		{name: "attached short flag", args: []string{"-cmcp_servers.demo.enabled=false"}, want: []string{"-c", "mcp_servers.demo-extra.enabled=false"}},
		{name: "short with equals", args: []string{`-c=mcp_servers."demo".enabled=true`}, want: []string{"-c", "mcp_servers.demo-extra.enabled=false"}},
		{name: "long with equals", args: []string{`--config=mcp_servers.'demo'.enabled=true`}, want: []string{"-c", "mcp_servers.demo-extra.enabled=false"}},
		{name: "shared prefix", args: []string{"-c", "mcp_servers.demo-extra.enabled=true"}, want: []string{"-c", "mcp_servers.demo.enabled=false"}},
		{name: "whole table", args: []string{"-c", "mcp_servers={}"}},
		{
			name: "end of options",
			args: []string{"--", "-c", "mcp_servers.demo.enabled=true"},
			want: []string{"-c", "mcp_servers.demo.enabled=false", "-c", "mcp_servers.demo-extra.enabled=false"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := codexMCPDisableArgs([]string{"demo", "demo-extra"}, nil, tc.args)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("MCP flags for %q = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}

func TestFinalizeTurnResultPreservesTailErrorAcrossOffload(t *testing.T) {
	largePrefix := strings.Repeat("info: scanning repository files...\n", 500)
	raw := largePrefix +
		"ERROR: Reconnecting... 5/5\n" +
		"ERROR: stream disconnected before completion: OpenAI can't be reached (502: you can retry your request)\n" +
		"tokens used\n237,674\n"

	res := finalizeTurnResult(
		context.Background(),
		"codex",
		[]string{"exec"},
		RunTurnInput{
			WorkspaceRoot: t.TempDir(),
			Offload: func(context.Context, string, string, string, string, string) (string, error) {
				return "artifact:test-big-output", nil
			},
		},
		ProcessResult{ExitCode: 1},
		raw,
	)

	if res.OutputArtifactRef != "artifact:test-big-output" {
		t.Fatalf("expected artifact ref preserved, got %q", res.OutputArtifactRef)
	}
	if !strings.Contains(res.ErrorExcerpt, "stream disconnected before completion") {
		t.Fatalf("expected ErrorExcerpt to capture real tail error, got %q", res.ErrorExcerpt)
	}
	if strings.Contains(res.ErrorExcerpt, "truncated") {
		t.Fatalf("ErrorExcerpt must never degrade to ...(truncated), got %q", res.ErrorExcerpt)
	}
	if !strings.Contains(res.RawOutput, "stream disconnected before completion") {
		t.Fatalf("expected offloaded RawOutput tail preview to contain real error, got %q", res.RawOutput)
	}
}

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmds := [][]string{
		{"init"},
		{"config", "user.email", "test@jtao.local"},
		{"config", "user.name", "jtao-test"},
	}
	for _, args := range cmds {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	return dir
}
