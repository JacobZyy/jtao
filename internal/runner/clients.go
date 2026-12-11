package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/JacobZyy/jtao/internal/configfile"
)

// ReadinessCheck reports whether a client CLI is installed and runnable.
type ReadinessCheck struct {
	OK          bool     `json:"ok"`
	Provider    string   `json:"provider"`
	BinaryPath  string   `json:"binaryPath,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	NextActions []string `json:"nextActions,omitempty"`
}

// RunTurnInput specifies a single agent turn execution.
type RunTurnInput struct {
	WorkspaceRoot string
	ExecutionCwd  string
	SessionID     string
	WorkItemID    string
	SystemPrompt  string
	UserPrompt    string
	OutputSchema  []byte // Optional JSON Schema passed to Codex --output-schema
	SandboxMode   string // Optional explicit sandbox mode (empty = respect user config.toml, fallback workspace-write)
	Timeout       time.Duration
	Env           []string
	ExtraArgs     []string
	Offload       OffloadHook
}

// RunTurnResult returns normalized execution output, parsed JSON, and safety flags.
type RunTurnResult struct {
	ExitCode          int            `json:"exitCode"`
	TimedOut          bool           `json:"timedOut"`
	Aborted           bool           `json:"aborted"`
	TreeAlive         bool           `json:"treeAlive"`
	KillEscalated     bool           `json:"killEscalated"`
	ChildPID          int            `json:"childPid,omitempty"`
	RawOutput         string         `json:"rawOutput"`
	ErrorExcerpt      string         `json:"errorExcerpt,omitempty"`
	ParsedJSON        map[string]any `json:"parsedJson,omitempty"`
	OutputArtifactRef string         `json:"outputArtifactRef,omitempty"`
	ElapsedMs         int64          `json:"elapsedMs"`
	Command           string         `json:"command"`
	Args              []string       `json:"args"`
	Error             string         `json:"error,omitempty"`
}

// AgentRunner is the single unified interface shared by Solo and Team schedulers.
type AgentRunner interface {
	ID() string
	CheckReadiness() ReadinessCheck
	RunTurn(ctx context.Context, in RunTurnInput) (RunTurnResult, error)
}

// ResolveRunner returns the built-in AgentRunner for codex or claude.
func ResolveRunner(provider string) (AgentRunner, error) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "codex":
		return CodexRunner{}, nil
	case "claude":
		return ClaudeRunner{}, nil
	default:
		return nil, fmt.Errorf("unsupported agent provider: %q (supported: codex, claude)", provider)
	}
}

// fallbackBinDirsForHome lists standard user/package-manager binary directories that GUI apps
// (such as macOS Codex Desktop) often omit from their minimal launchd PATH.
func fallbackBinDirsForHome(home string) []string {
	var dirs []string
	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "go", "bin"),
			filepath.Join(home, ".vite-plus", "bin"),
			filepath.Join(home, ".volta", "bin"),
			filepath.Join(home, ".fnm", "current", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, ".bun", "bin"),
		)
	}
	dirs = append(dirs,
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/bin",
		"/usr/local/go/bin",
	)
	return dirs
}

func resolveHomeFromEnv(env []string) string {
	if home := strings.TrimSpace(envLookup(env, "HOME")); home != "" {
		return home
	}
	if home, err := os.UserHomeDir(); err == nil {
		return strings.TrimSpace(home)
	}
	return ""
}

func envLookup(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return strings.TrimPrefix(env[i], prefix)
		}
	}
	return ""
}

// ResolveBinaryInEnv locates an executable by scanning the PATH inside env in order.
// For paths containing a separator, it checks the explicit path directly.
func ResolveBinaryInEnv(name string, env []string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("%w: empty command", exec.ErrNotFound)
	}
	if strings.ContainsRune(name, filepath.Separator) {
		info, err := os.Stat(name)
		if err != nil {
			return "", err
		}
		if info.IsDir() || info.Mode()&0o111 == 0 {
			return "", &os.PathError{Op: "exec", Path: name, Err: os.ErrPermission}
		}
		return name, nil
	}

	effectiveEnv := env
	if len(effectiveEnv) == 0 {
		effectiveEnv = BuildAugmentedEnv(nil, "")
	}
	pathVal := envLookup(effectiveEnv, "PATH")
	var permDeniedPath string
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode()&0o111 != 0 {
			return candidate, nil
		}
		if permDeniedPath == "" {
			permDeniedPath = candidate
		}
	}
	if permDeniedPath != "" {
		return "", &os.PathError{Op: "exec", Path: permDeniedPath, Err: os.ErrPermission}
	}
	return "", fmt.Errorf("%w: %s", exec.ErrNotFound, name)
}

// ResolveBinary locates an executable via PATH first, then falls back to common user/Homebrew
// bin directories so background runners launched from GUI apps still find codex/claude.
func ResolveBinary(name string) (string, error) {
	return ResolveBinaryInEnv(name, BuildAugmentedEnv(nil, ""))
}

// BuildAugmentedEnv returns an environment slice whose PATH includes extraBinDir and standard
// user/Homebrew bin directories (preserving existing PATH entries and order).
func BuildAugmentedEnv(baseEnv []string, extraBinDir string) []string {
	env := baseEnv
	if len(env) == 0 {
		env = os.Environ()
	}
	var extras []string
	if strings.TrimSpace(extraBinDir) != "" {
		extras = append(extras, strings.TrimSpace(extraBinDir))
	}
	extras = append(extras, fallbackBinDirsForHome(resolveHomeFromEnv(env))...)

	out := make([]string, 0, len(env)+1)
	pathFound := false
	for _, kv := range env {
		if !strings.HasPrefix(kv, "PATH=") {
			out = append(out, kv)
			continue
		}
		pathFound = true
		existing := strings.TrimPrefix(kv, "PATH=")
		out = append(out, "PATH="+mergePATH(existing, extras))
	}
	if !pathFound {
		out = append(out, "PATH="+mergePATH("/usr/bin:/bin:/usr/sbin:/sbin", extras))
	}
	return out
}

func mergePATH(existing string, extras []string) string {
	seen := make(map[string]bool)
	var parts []string
	for _, entry := range filepath.SplitList(existing) {
		if entry == "" {
			continue
		}
		clean := filepath.Clean(entry)
		if !seen[clean] {
			seen[clean] = true
			parts = append(parts, entry)
		}
	}
	for _, dir := range extras {
		if dir == "" {
			continue
		}
		clean := filepath.Clean(dir)
		if seen[clean] {
			continue
		}
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			seen[clean] = true
			parts = append(parts, dir)
		}
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

// CodexRunner invokes the native `codex exec` CLI with optional --output-schema.
type CodexRunner struct{}

func (CodexRunner) ID() string { return "codex" }

func (CodexRunner) CheckReadiness() ReadinessCheck {
	path, err := ResolveBinary("codex")
	if err != nil {
		return ReadinessCheck{
			OK:          false,
			Provider:    "codex",
			Reason:      "codex CLI not found on PATH or fallback user bin dirs",
			NextActions: []string{"Install Codex CLI or pass --provider claude."},
		}
	}
	return ReadinessCheck{OK: true, Provider: "codex", BinaryPath: path}
}

func (CodexRunner) RunTurn(ctx context.Context, in RunTurnInput) (RunTurnResult, error) {
	cwd := strings.TrimSpace(in.ExecutionCwd)
	if cwd == "" {
		cwd = in.WorkspaceRoot
	}
	prompt := composePrompt(in.SystemPrompt, in.UserPrompt)

	cfg, err := configfile.LoadExecutionConfig()
	if err != nil {
		return RunTurnResult{}, err
	}
	env := buildExecutionEnv(in.Env, cfg)

	var tempFiles []string
	defer func() {
		for _, f := range tempFiles {
			_ = os.Remove(f)
		}
	}()

	args := []string{"exec", "--skip-git-repo-check"}
	if shouldDisableCodexFastMode(in, env) {
		args = append(args, "--disable", "fast_mode")
	}
	sandboxVal, passSandbox := resolveCodexSandboxFlag(in, env)
	if passSandbox {
		args = append(args, "--sandbox", sandboxVal)
	}
	if in.SandboxMode == "read-only" {
		args = append([]string{"--ask-for-approval", "never"}, args...)
	}
	if sandboxVal == "workspace-write" && IsLinkedWorktree(cwd) {
		if commonDir, err := ResolveGitCommonDir(cwd); err == nil && commonDir != "" {
			args = append(args, "--add-dir", commonDir)
		}
	}
	lastMsgPath := ""

	if len(in.OutputSchema) > 0 {
		schemaFile, err := os.CreateTemp("", "jtao-codex-schema-*.json")
		if err != nil {
			return RunTurnResult{}, fmt.Errorf("create output schema temp file: %w", err)
		}
		_, writeErr := schemaFile.Write(in.OutputSchema)
		closeErr := schemaFile.Close()
		tempFiles = append(tempFiles, schemaFile.Name())
		if writeErr != nil || closeErr != nil {
			return RunTurnResult{}, fmt.Errorf("write output schema: %v %v", writeErr, closeErr)
		}
		args = append(args, "--output-schema", schemaFile.Name())
	}

	if outFile, err := os.CreateTemp("", "jtao-codex-last-*.txt"); err == nil {
		lastMsgPath = outFile.Name()
		_ = outFile.Close()
		tempFiles = append(tempFiles, lastMsgPath)
		args = append(args, "--output-last-message", lastMsgPath)
	}

	args = append(args, codexMCPDisableArgs(cfg.CodexDisableMcpServers, env, in.ExtraArgs)...)
	args = append(args, in.ExtraArgs...)
	args = append(args, prompt)

	binPath, err := ResolveBinaryInEnv("codex", env)
	if err != nil {
		return RunTurnResult{
			ExitCode: -1,
			Command:  "codex",
			Args:     args,
			Error:    err.Error(),
		}, nil
	}
	env = BuildAugmentedEnv(env, filepath.Dir(binPath))

	procRes := ExecProcessGroup(ctx, binPath, args, cwd, env, NormalizeTimeout(in.Timeout))
	raw := strings.TrimSpace(procRes.Stdout + "\n" + procRes.Stderr)
	if lastMsgPath != "" {
		if msgBytes, err := os.ReadFile(lastMsgPath); err == nil && len(strings.TrimSpace(string(msgBytes))) > 0 {
			raw = strings.TrimSpace(string(msgBytes))
		}
	}

	return finalizeTurnResult(ctx, "codex", args, in, procRes, raw), nil
}

// ClaudeRunner invokes `claude -p --output-format json`.
type ClaudeRunner struct{}

func (ClaudeRunner) ID() string { return "claude" }

func (ClaudeRunner) CheckReadiness() ReadinessCheck {
	path, err := ResolveBinary("claude")
	if err != nil {
		return ReadinessCheck{
			OK:          false,
			Provider:    "claude",
			Reason:      "claude CLI not found on PATH or fallback user bin dirs",
			NextActions: []string{"Install Claude Code CLI or pass --provider codex."},
		}
	}
	return ReadinessCheck{OK: true, Provider: "claude", BinaryPath: path}
}

func (ClaudeRunner) RunTurn(ctx context.Context, in RunTurnInput) (RunTurnResult, error) {
	cwd := strings.TrimSpace(in.ExecutionCwd)
	if cwd == "" {
		cwd = in.WorkspaceRoot
	}
	args := []string{"-p", "--output-format", "json"}
	if strings.TrimSpace(in.SystemPrompt) != "" {
		args = append(args, "--append-system-prompt", strings.TrimSpace(in.SystemPrompt))
	}
	args = append(args, in.ExtraArgs...)
	if in.SandboxMode == "read-only" {
		args = append(args, "--safe-mode", "--strict-mcp-config", "--tools", "Read,Glob,Grep", "--")
	}
	args = append(args, in.UserPrompt)

	cfg, err := configfile.LoadExecutionConfig()
	if err != nil {
		return RunTurnResult{}, err
	}
	env := buildExecutionEnv(in.Env, cfg)
	binPath, err := ResolveBinaryInEnv("claude", env)
	if err != nil {
		return RunTurnResult{
			ExitCode: -1,
			Command:  "claude",
			Args:     args,
			Error:    err.Error(),
		}, nil
	}
	env = BuildAugmentedEnv(env, filepath.Dir(binPath))

	procRes := ExecProcessGroup(ctx, binPath, args, cwd, env, NormalizeTimeout(in.Timeout))
	raw := strings.TrimSpace(procRes.Stdout)
	if raw == "" {
		raw = strings.TrimSpace(procRes.Stderr)
	}
	return finalizeTurnResult(ctx, "claude", args, in, procRes, raw), nil
}

func finalizeTurnResult(ctx context.Context, cmd string, args []string, in RunTurnInput, procRes ProcessResult, raw string) RunTurnResult {
	var parsed map[string]any
	if procRes.ExitCode == 0 {
		parsed = ExtractJSONObject(raw)
		// Claude --output-format json wraps the assistant text in {"result": "..."}.
		if parsed != nil && cmd == "claude" {
			if inner, ok := parsed["result"].(string); ok {
				if innerObj := ExtractJSONObject(inner); innerObj != nil {
					parsed = innerObj
				}
			}
		}
	}

	errorExcerpt := ""
	if parsed == nil && (procRes.ExitCode != 0 || procRes.Err != nil || procRes.TimedOut) {
		errorExcerpt = ExtractFailureExcerpt(raw, 280)
	}

	artifactRef := ""
	displayRaw := raw
	if in.Offload != nil && len(raw) >= defaultOffloadThreshold {
		if ref, err := in.Offload(ctx, in.WorkspaceRoot, in.SessionID, in.WorkItemID, "agent:"+cmd, raw); err == nil && ref != "" {
			artifactRef = ref
			displayRaw = fmt.Sprintf("[offloaded to %s (%d bytes)]\n...(showing tail)\n%s", ref, len(raw), clipTailText(raw, 600))
		}
	}

	errMsg := ""
	if procRes.Err != nil {
		errMsg = procRes.Err.Error()
	}

	return RunTurnResult{
		ExitCode:          procRes.ExitCode,
		TimedOut:          procRes.TimedOut,
		Aborted:           procRes.Aborted,
		TreeAlive:         procRes.TreeAlive,
		KillEscalated:     procRes.KillEscalated,
		ChildPID:          procRes.ChildPID,
		RawOutput:         displayRaw,
		ErrorExcerpt:      errorExcerpt,
		ParsedJSON:        parsed,
		OutputArtifactRef: artifactRef,
		ElapsedMs:         procRes.ElapsedMs,
		Command:           cmd,
		Args:              args,
		Error:             errMsg,
	}
}

// ExtractJSONObject parses a raw JSON object or extracts the last fenced/bare JSON object from agent output.
func ExtractJSONObject(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && obj != nil {
		return obj
	}

	// Scan for fenced ```json ... ``` block.
	if start := strings.LastIndex(trimmed, "```json"); start >= 0 {
		sub := trimmed[start+len("```json"):]
		if end := strings.Index(sub, "```"); end >= 0 {
			candidate := strings.TrimSpace(sub[:end])
			if err := json.Unmarshal([]byte(candidate), &obj); err == nil && obj != nil {
				return obj
			}
		}
	}

	// Fallback: outermost balanced braces from last '}' backwards.
	end := strings.LastIndexByte(trimmed, '}')
	if end < 0 {
		return nil
	}
	for i := strings.IndexByte(trimmed, '{'); i >= 0 && i < end; {
		candidate := trimmed[i : end+1]
		if err := json.Unmarshal([]byte(candidate), &obj); err == nil && obj != nil {
			return obj
		}
		next := strings.IndexByte(trimmed[i+1:], '{')
		if next < 0 {
			break
		}
		i += 1 + next
	}
	return nil
}

func composePrompt(systemPrompt, userPrompt string) string {
	sys := strings.TrimSpace(systemPrompt)
	usr := strings.TrimSpace(userPrompt)
	if sys == "" {
		return usr
	}
	if usr == "" {
		return sys
	}
	return sys + "\n\n" + usr
}

// ResolveExecutionCwd resolves a worktree path if active, otherwise absolute workspaceRoot.
func ResolveExecutionCwd(workspaceRoot string, wt *WorktreeHandle) string {
	if wt != nil && wt.Enabled && strings.TrimSpace(wt.Path) != "" {
		return wt.Path
	}
	abs, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return workspaceRoot
	}
	return abs
}

func shouldDisableCodexFastMode(in RunTurnInput, env []string) bool {
	for i, arg := range in.ExtraArgs {
		if arg == "--enable=fast_mode" || arg == "--disable=fast_mode" {
			return false
		}
		if (arg == "--enable" || arg == "--disable") && i+1 < len(in.ExtraArgs) && in.ExtraArgs[i+1] == "fast_mode" {
			return false
		}
		if strings.HasPrefix(arg, "--config=") {
			cfg := strings.TrimPrefix(arg, "--config=")
			if strings.HasPrefix(cfg, "service_tier=") || strings.HasPrefix(cfg, "features.fast_mode=") {
				return false
			}
		}
		if (arg == "-c" || arg == "--config") && i+1 < len(in.ExtraArgs) {
			next := in.ExtraArgs[i+1]
			if strings.HasPrefix(next, "service_tier=") || strings.HasPrefix(next, "features.fast_mode=") {
				return false
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(envLookup(env, "JTAO_CODEX_FAST"))) {
	case "1", "true", "on", "inherit":
		return false
	default:
		return true
	}
}

func resolveCodexSandboxFlag(in RunTurnInput, env []string) (string, bool) {
	for _, arg := range in.ExtraArgs {
		if arg == "--sandbox" || arg == "-s" || strings.HasPrefix(arg, "--sandbox=") {
			return "", false
		}
	}
	if mode := strings.TrimSpace(in.SandboxMode); mode != "" {
		if strings.EqualFold(mode, "inherit") {
			return "", false
		}
		return mode, true
	}
	if envMode := strings.TrimSpace(envLookup(env, "JTAO_CODEX_SANDBOX")); envMode != "" {
		if strings.EqualFold(envMode, "inherit") {
			return "", false
		}
		return envMode, true
	}
	if userCodexConfigHasSandboxMode(env) {
		return "", false
	}
	return "workspace-write", true
}

// userCodexConfigHasSandboxMode reports whether the user's Codex config.toml declares
// a top-level sandbox_mode key so jtao respects it instead of overriding with --sandbox.
func userCodexConfigHasSandboxMode(env []string) bool {
	configDir := strings.TrimSpace(envLookup(env, "CODEX_HOME"))
	if configDir == "" {
		home := resolveHomeFromEnv(env)
		if home == "" {
			return false
		}
		configDir = filepath.Join(home, ".codex")
	}
	data, err := os.ReadFile(filepath.Join(configDir, "config.toml"))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// Stop scanning once a TOML table section starts; sandbox_mode is a top-level key.
		if strings.HasPrefix(trimmed, "[") {
			break
		}
		if idx := strings.IndexByte(trimmed, '='); idx > 0 {
			key := strings.TrimSpace(trimmed[:idx])
			val := strings.TrimSpace(trimmed[idx+1:])
			if key == "sandbox_mode" && val != "" {
				return true
			}
		}
	}
	return false
}

// ExtractFailureExcerpt extracts the most actionable error line from raw agent output,
// scanning from the tail so large logs never lose their final ERROR/fatal line.
func ExtractFailureExcerpt(raw string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = 280
	}
	lines := strings.Split(raw, "\n")
	var lastUseful string
	for i := len(lines) - 1; i >= 0; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if isIgnoredFailureLine(trimmed) {
			continue
		}
		if lastUseful == "" {
			lastUseful = trimmed
		}
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "error:") ||
			strings.HasPrefix(lower, "fatal:") ||
			strings.HasPrefix(lower, "panic:") ||
			strings.Contains(lower, "stream disconnected") ||
			strings.Contains(lower, "workspace routing discovery failed") ||
			strings.Contains(lower, "operation not permitted") ||
			strings.Contains(lower, "invalid_json_schema") {
			return trimExcerptRunes(trimmed, maxRunes)
		}
	}
	return trimExcerptRunes(lastUseful, maxRunes)
}

func isIgnoredFailureLine(trimmed string) bool {
	if trimmed == "" {
		return true
	}
	lower := strings.ToLower(trimmed)
	if lower == "...(truncated)" ||
		lower == "...(showing tail)" ||
		lower == "tokens used" ||
		strings.HasPrefix(lower, "[offloaded to ") ||
		strings.HasPrefix(lower, "error: reconnecting...") {
		return true
	}
	// Ignore standalone formatted token count lines such as "237,674".
	allDigitsOrComma := true
	for _, r := range trimmed {
		if (r < '0' || r > '9') && r != ',' {
			allDigitsOrComma = false
			break
		}
	}
	return allDigitsOrComma
}

func trimExcerptRunes(s string, maxRunes int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= maxRunes {
		return string(runes)
	}
	return string(runes[:maxRunes]) + "..."
}

func clipTailText(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[len(runes)-maxRunes:])
}
