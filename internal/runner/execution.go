package runner

import (
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/JacobZyy/jtao/internal/configfile"
)

const (
	nodeOldSpaceFlag = "--max-old-space-size"
	codexMCPKey      = "mcp_servers"
)

func buildTurnEnv(cwd string, base []string, cfg configfile.ExecutionConfig) []string {
	env, _ := worktreeEnv(cwd, buildExecutionEnv(base, cfg), loadWorktreeConfig().SharedCacheEnabled)
	return env
}

func buildExecutionEnv(base []string, cfg configfile.ExecutionConfig) []string {
	if len(base) == 0 {
		base = os.Environ()
	}
	env := slices.Clone(base)
	for key, value := range cfg.ChildEnv {
		prefix := key + "="
		if !slices.ContainsFunc(base, func(entry string) bool { return strings.HasPrefix(entry, prefix) }) {
			env = append(env, prefix+value)
		}
	}

	sizeMB := cfg.NodeMaxOldSpaceMB
	if override, err := strconv.Atoi(strings.TrimSpace(envLookup(env, "JTAO_NODE_MAX_OLD_SPACE_MB"))); err == nil && override >= 0 {
		sizeMB = override
	}
	if options := envLookup(env, "NODE_OPTIONS"); sizeMB > 0 && !hasNodeOldSpaceOption(options) {
		limit := nodeOldSpaceFlag + "=" + strconv.Itoa(sizeMB)
		if options != "" {
			limit = options + " " + limit
		}
		// The last value for an environment key wins when starting the subprocess.
		env = append(env, "NODE_OPTIONS="+limit)
	}
	return BuildAugmentedEnv(env, "")
}

func hasNodeOldSpaceOption(options string) bool {
	// NODE_OPTIONS splits on spaces outside double quotes and allows escapes inside them.
	var token strings.Builder
	quoted := false
	for i := 0; i < len(options); i++ {
		ch := options[i]
		switch {
		case ch == '"':
			quoted = !quoted
		case ch == '\\' && quoted && i+1 < len(options):
			i++
			token.WriteByte(options[i])
		case ch == ' ' && !quoted:
			if isNodeOldSpaceOption(token.String()) {
				return true
			}
			token.Reset()
		default:
			token.WriteByte(ch)
		}
	}
	return isNodeOldSpaceOption(token.String())
}

func isNodeOldSpaceOption(option string) bool {
	name, _, _ := strings.Cut(option, "=")
	return strings.ReplaceAll(name, "_", "-") == nodeOldSpaceFlag
}

func codexMCPDisableArgs(configured []string, env, extraArgs []string) []string {
	fromEnv := envLookup(env, "JTAO_CODEX_DISABLE_MCPS")
	if len(configured) == 0 && fromEnv == "" {
		return nil
	}
	skip, wholeTable := codexMCPOverrides(extraArgs)
	if wholeTable {
		return nil
	}

	var args, entries []string
	for _, entry := range slices.Concat(configured, strings.Split(fromEnv, ",")) {
		name := strings.TrimSpace(entry)
		if name == "" || skip[name] {
			continue
		}
		skip[name] = true
		// Codex splits override paths on dots and treats literal quotes as part of the name.
		if strings.ContainsAny(name, `.="'`) {
			key, _ := json.Marshal(name)
			entries = append(entries, string(key)+"={enabled=false}")
			continue
		}
		args = append(args, "-c", codexMCPKey+"."+name+".enabled=false")
	}
	if len(entries) > 0 {
		// A table assignment must precede the dotted assignments that add to it.
		args = append([]string{"-c", codexMCPKey + "={" + strings.Join(entries, ", ") + "}"}, args...)
	}
	return args
}

func codexMCPOverrides(args []string) (names map[string]bool, wholeTable bool) {
	names = make(map[string]bool)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		var value string
		switch {
		case arg == "-c" || arg == "--config":
			if i+1 < len(args) {
				i++
				value = args[i]
			}
		case strings.HasPrefix(arg, "--config="):
			value = strings.TrimPrefix(arg, "--config=")
		case strings.HasPrefix(arg, "-c"):
			value = strings.TrimPrefix(arg[2:], "=")
		}
		key, _, assigned := strings.Cut(value, "=")
		if !assigned {
			continue
		}
		key = strings.TrimSpace(key)
		if key == codexMCPKey {
			return nil, true
		}
		if path, ok := strings.CutPrefix(key, codexMCPKey+"."); ok {
			names[codexMCPOverrideName(path)] = true
		}
	}
	return names, false
}

func codexMCPOverrideName(path string) string {
	if strings.HasPrefix(path, `"`) {
		if quoted, err := strconv.QuotedPrefix(path); err == nil {
			name, _ := strconv.Unquote(quoted)
			return name
		}
	}
	if literal, ok := strings.CutPrefix(path, "'"); ok {
		if name, _, ok := strings.Cut(literal, "'"); ok {
			return name
		}
	}
	name, _, _ := strings.Cut(path, ".")
	return name
}
