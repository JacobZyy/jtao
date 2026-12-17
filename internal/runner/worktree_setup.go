package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const defaultWorktreeSetupTimeout = 5 * time.Minute

// WorktreeSetupSource describes a repository-defined worktree initialization script.
type WorktreeSetupSource struct {
	Host       string `json:"host"`
	ConfigPath string `json:"configPath"`
	Script     string `json:"script"`
}

type setupCandidate struct {
	host    string
	relPath string
	format  string // "shell" | "codex-toml"
}

// ResolveWorktreeSetup locates the best worktree initialization script inside worktreeDir.
// Host-neutral .jtao/worktree-setup.sh takes precedence, followed by provider-specific
// definitions (such as Codex's .codex/environments/environment.toml), then shared fallbacks.
func ResolveWorktreeSetup(provider, worktreeDir string) (*WorktreeSetupSource, error) {
	candidates := setupCandidatesForProvider(provider)
	for _, cand := range candidates {
		fullPath := filepath.Join(worktreeDir, filepath.FromSlash(cand.relPath))
		info, err := os.Stat(fullPath)
		if err != nil || info.IsDir() {
			continue
		}
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			return nil, fmt.Errorf("read worktree setup %s: %w", cand.relPath, err)
		}

		var script string
		switch cand.format {
		case "shell":
			script = strings.TrimSpace(string(raw))
		case "codex-toml":
			parsed, found, err := ParseCodexEnvironmentSetupScript(string(raw))
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", cand.relPath, err)
			}
			if !found {
				continue
			}
			script = strings.TrimSpace(parsed)
		}

		if script == "" {
			continue
		}
		return &WorktreeSetupSource{
			Host:       cand.host,
			ConfigPath: cand.relPath,
			Script:     script,
		}, nil
	}
	return nil, nil
}

func setupCandidatesForProvider(provider string) []setupCandidate {
	norm := strings.ToLower(strings.TrimSpace(provider))
	candidates := []setupCandidate{
		{host: "jtao", relPath: ".jtao/worktree-setup.sh", format: "shell"},
	}

	switch norm {
	case "claude":
		candidates = append(candidates,
			setupCandidate{host: "claude", relPath: ".claude/worktree-setup.sh", format: "shell"},
			setupCandidate{host: "codex", relPath: ".codex/environments/environment.toml", format: "codex-toml"},
			setupCandidate{host: "codex", relPath: ".codex/environment.toml", format: "codex-toml"},
		)
	default:
		candidates = append(candidates,
			setupCandidate{host: "codex", relPath: ".codex/environments/environment.toml", format: "codex-toml"},
			setupCandidate{host: "codex", relPath: ".codex/environment.toml", format: "codex-toml"},
		)
	}
	return candidates
}

// RunWorktreeSetup resolves and executes any repository worktree setup script inside worktreeDir.
func RunWorktreeSetup(ctx context.Context, worktreeDir, provider string, env []string, timeout time.Duration) (*WorktreeSetupSource, error) {
	source, err := ResolveWorktreeSetup(provider, worktreeDir)
	if err != nil {
		return source, err
	}
	cfg := loadWorktreeConfig()
	effectiveEnv, primary := worktreeEnv(worktreeDir, BuildAugmentedEnv(env, ""), cfg.SharedCacheEnabled)
	if source == nil {
		if primary != "" && cfg.SharedCacheEnabled {
			return nil, shareNodeModules(worktreeDir, primary)
		}
		return nil, nil
	}
	if timeout <= 0 {
		timeout = defaultWorktreeSetupTimeout
	}
	res := ExecProcessGroup(ctx, "sh", []string{"-c", source.Script}, worktreeDir, effectiveEnv, timeout)
	if res.StartFailed || res.TimedOut || res.Aborted || res.ExitCode != 0 {
		excerpt := strings.TrimSpace(res.Stderr)
		if excerpt == "" {
			excerpt = strings.TrimSpace(res.Stdout)
		}
		if len(excerpt) > 800 {
			excerpt = excerpt[len(excerpt)-800:]
		}
		return source, fmt.Errorf("worktree setup %s failed (exit=%d timedOut=%v): %s",
			source.ConfigPath, res.ExitCode, res.TimedOut, excerpt)
	}
	return source, nil
}

// ParseCodexEnvironmentSetupScript extracts the `script` string value under the `[setup]`
// table of a Codex environment.toml file without introducing an external TOML parser dependency.
func ParseCodexEnvironmentSetupScript(content string) (string, bool, error) {
	inSetup := false
	pos := 0
	n := len(content)

	for pos < n {
		lineStart := pos
		lineEnd := strings.IndexByte(content[pos:], '\n')
		var line string
		if lineEnd < 0 {
			line = content[pos:]
			pos = n
		} else {
			line = content[pos : pos+lineEnd]
			pos = pos + lineEnd + 1
		}

		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		if strings.HasPrefix(trimmed, "[") {
			header := trimmed
			if idx := strings.IndexByte(header, '#'); idx >= 0 {
				header = strings.TrimSpace(header[:idx])
			}
			inSetup = header == "[setup]"
			continue
		}

		if !inSetup {
			continue
		}

		eqIdx := strings.IndexByte(trimmed, '=')
		if eqIdx <= 0 {
			continue
		}
		key := strings.TrimSpace(trimmed[:eqIdx])
		if key != "script" {
			continue
		}

		// Locate '=' in the original content slice so multiline strings keep exact formatting.
		rawEq := strings.IndexByte(content[lineStart:], '=')
		if rawEq < 0 {
			continue
		}
		valPos := lineStart + rawEq + 1
		for valPos < n && (content[valPos] == ' ' || content[valPos] == '\t') {
			valPos++
		}
		val, _, err := parseTOMLStringValue(content, valPos)
		if err != nil {
			return "", false, err
		}
		return val, true, nil
	}

	return "", false, nil
}

func parseTOMLStringValue(s string, start int) (string, int, error) {
	if start >= len(s) {
		return "", start, fmt.Errorf("missing value for [setup].script")
	}

	// Multiline literal string: '''...'''
	if strings.HasPrefix(s[start:], "'''") {
		bodyStart := start + 3
		if bodyStart < len(s) && s[bodyStart] == '\r' {
			bodyStart++
		}
		if bodyStart < len(s) && s[bodyStart] == '\n' {
			bodyStart++
		}
		end := strings.Index(s[bodyStart:], "'''")
		if end < 0 {
			return "", start, fmt.Errorf("unterminated multiline literal string in [setup].script")
		}
		return s[bodyStart : bodyStart+end], bodyStart + end + 3, nil
	}

	// Multiline basic string: """..."""
	if strings.HasPrefix(s[start:], `"""`) {
		bodyStart := start + 3
		if bodyStart < len(s) && s[bodyStart] == '\r' {
			bodyStart++
		}
		if bodyStart < len(s) && s[bodyStart] == '\n' {
			bodyStart++
		}
		return scanTOMLBasicString(s, bodyStart, true)
	}

	// Single-line literal string: '...'
	if s[start] == '\'' {
		end := strings.IndexByte(s[start+1:], '\'')
		if end < 0 {
			return "", start, fmt.Errorf("unterminated literal string in [setup].script")
		}
		return s[start+1 : start+1+end], start + 1 + end + 1, nil
	}

	// Single-line basic string: "..."
	if s[start] == '"' {
		return scanTOMLBasicString(s, start+1, false)
	}

	return "", start, fmt.Errorf("unsupported value syntax for [setup].script")
}

func scanTOMLBasicString(s string, start int, multiline bool) (string, int, error) {
	var b strings.Builder
	i := start
	for i < len(s) {
		if multiline && strings.HasPrefix(s[i:], `"""`) {
			return b.String(), i + 3, nil
		}
		ch := s[i]
		if !multiline && ch == '"' {
			return b.String(), i + 1, nil
		}
		if ch == '\\' && i+1 < len(s) {
			next := s[i+1]
			switch next {
			case 'n':
				b.WriteByte('\n')
				i += 2
				continue
			case 'r':
				b.WriteByte('\r')
				i += 2
				continue
			case 't':
				b.WriteByte('\t')
				i += 2
				continue
			case '"':
				b.WriteByte('"')
				i += 2
				continue
			case '\\':
				b.WriteByte('\\')
				i += 2
				continue
			case '\n', '\r':
				if multiline {
					i += 2
					for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
						i++
					}
					continue
				}
			}
		}
		b.WriteByte(ch)
		i++
	}
	return "", start, fmt.Errorf("unterminated basic string in [setup].script")
}
