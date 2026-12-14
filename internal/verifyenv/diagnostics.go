package verifyenv

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// FailureKind describes an unsuccessful execution, never a receipt mismatch.
// Only positive command diagnostics are eligible for a repair.
type FailureKind string

const (
	Business       FailureKind = "business"
	Start          FailureKind = "start"
	MissingCommand FailureKind = "command-not-found"
	ShellGlob      FailureKind = "shell-glob"
	ShellSyntax    FailureKind = "shell-syntax"
	MissingEnv     FailureKind = "missing-env"
	Toolchain      FailureKind = "missing-toolchain"
	Offline        FailureKind = "offline-dependency"
	Timeout        FailureKind = "timeout"
)

func (k FailureKind) Repairable() bool {
	switch k {
	case MissingCommand, ShellGlob, ShellSyntax, MissingEnv, Toolchain, Offline:
		return true
	}
	return false
}

// Match concrete diagnostics, not arbitrary mentions of "not found", ENOENT
// opening a data file, a process exit code, or a compiler's "syntax error".
const (
	lineStart   = `(?im)^[ \t]*`
	shellPrefix = `(?:\S*/)?(?:sh|bash|dash|zsh|fish|ksh)`
	lineNumber  = `:(?:[ \t]*(?:-c:|(?:line )?\d+:))*[ \t]*`
)

var diagnostics = []struct {
	kind FailureKind
	re   *regexp.Regexp
}{
	// Search the entire log for tests and compilers first. A test can print
	// the exact shell error it is asserting against.
	{Business, regexp.MustCompile(lineStart + `(?:--- FAIL:|FAIL(?:\s|$)|FAILED\s+\S+|panic:|fatal error:|error\[E\d+\]|error TS\d+)`)},
	{Business, regexp.MustCompile(`(?i)\.(?:go|ts|tsx|js|jsx|java|kt|rs|c|cc|cpp|h|py):(?:\d+| *\[)|\b(?:cannot find symbol|compilation (failure|error|failed)|undefined reference to|\[build failed\])`)},
	{Business, regexp.MustCompile(`(?i)\b(?:assertion(error|failederror| failed| failure)|comparisonfailure|assert(equal|true|false|equals)?\(|there (are|were) test failures|tests? failed|failures?:\s*[1-9]|errors?:\s*[1-9]|expected:.+but was:)`)},

	{ShellGlob, regexp.MustCompile(lineStart + `(?:(?:\S*/)?(?:zsh|fish)` + lineNumber + `)?(?:no matches found\b|no matches for (wildcard|pattern))`)},
	{ShellSyntax, regexp.MustCompile(lineStart + `(?:` + shellPrefix + `|[^\s:]+\.sh)` + lineNumber + `(?:syntax error\b|parse error\b|unexpected EOF|unmatched ['"]|bad substitution)`)},
	{MissingCommand, regexp.MustCompile(lineStart + `(?:(?:` + shellPrefix + `|[^\s:]+\.sh)` + lineNumber + `)?(?:command not found\b|[^\s:]+: command not found\b)`)},
	{MissingCommand, regexp.MustCompile(lineStart + `(?:` + shellPrefix + `|(?:\S*/)?env|[^\s:]+\.sh)` + lineNumber + `(?:unknown command:|\S+: (?:not found|no such file or directory)\s*$)`)},
	{MissingCommand, regexp.MustCompile(`(?i)\b(?:spawn(?:Sync)?\s+\S+\s+ENOENT|executable file not found in \$PATH|exec(?:ve)?\s+\S+:\s*ENOENT)\b`)},

	{MissingEnv, regexp.MustCompile(`(?i)\b(?:missing (?:required )?env(?:ironment)? (?:var(?:iable)?|key)\b|(?:env(?:ironment)? (?:var(?:iable)? +)?['"]?\w+['"]?|\w+ env(?:ironment)? variable) (?:is |was )?(?:not (?:set|defined)|unset|required|missing|undefined))`)},
	{MissingEnv, regexp.MustCompile(`(?i)\b(?:\w+: (?:unbound variable|parameter not set|parameter null or not set)|set (?:the )?\w+ environment variable)\b`)},
	{MissingEnv, regexp.MustCompile(`\b(?:[A-Z][A-Z0-9]*_[A-Z_0-9]+|GOROOT|GOPATH|PATH) (?:is )?(?:required|missing|not set|unset|must be set|not defined correctly)\b`)},
	{Toolchain, regexp.MustCompile(`(?i)\b(?:no (?:suitable |matching |installed )?(?:toolchain|JDK|Java runtime|compiler is provided)|(?:missing|cannot find|could not find|unable to locate) (?:a |the )?(?:toolchain|JDK|Java runtime|go root|GOROOT))\b`)},
	{Toolchain, regexp.MustCompile(`(?i)\b(?:(?:toolchain|JDK|JAVA_HOME|GOROOT) .{0,90}(?:not installed|not found|invalid directory|not defined correctly)|rustup could not choose a version|no default toolchain configured)`)},

	{Offline, regexp.MustCompile(`(?i)(?:cannot access|could not resolve|no cached version|no matching package|(?:dependency|artifact|package|plugin) .{0,120}(?:not found|unavailable)).{0,500}\boffline\b`)},
	{Offline, regexp.MustCompile(`(?i)\boffline mode\b.{0,500}(?:has not been downloaded|not (?:cached|available)|could not resolve|missing|cannot download)|--offline was specified`)},
}

// Classify inspects the full output before clipping and returns the position of
// the important diagnostic so long build logs don't hide the actual failure.
func Classify(execError string, timedOut bool, output string) (FailureKind, int) {
	if timedOut {
		return Timeout, 0
	}
	if execError != "" {
		if !strings.Contains(execError, "working directory") && (strings.Contains(execError, "not found") || strings.Contains(execError, "ENOENT")) {
			return MissingCommand, 0
		}
		return Start, 0
	}
	for _, d := range diagnostics {
		if m := d.re.FindStringIndex(output); m != nil {
			return d.kind, m[0]
		}
	}
	return Business, 0
}

const sensitiveKey = `(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential|authorization|cookie|auth[_-]?key)`

var (
	ansiEscape    = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	sensitiveName = regexp.MustCompile(`(?i)` + sensitiveKey)
	credentials   = regexp.MustCompile(`(?i)(?:([\w.-]*` + sensitiveKey + `[\w.-]*['"]?[ \t]*[:=][ \t]*|--?[\w.-]*` + sensitiveKey + `[ \t]+))(?:bearer +|basic +)?(?:"[^"\n]*"|'[^'\n]*'|[^\s,;]+)`)
	bearer        = regexp.MustCompile(`(?i)\b(bearer|basic) +[a-z0-9+_./=-]+`)
	urlAuth       = regexp.MustCompile(`(://)[^/\s@]+@`)
	privateKey    = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)
)

// Redact is also applied when reading legacy excerpts and formatting audit
// messages. Hashes and the process result always refer to the original bytes.
func Redact(text string, env []string) string {
	if text == "" {
		return ""
	}
	text = ansiEscape.ReplaceAllString(text, "")
	text = privateKey.ReplaceAllString(text, "[REDACTED]")
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if ok && value != "" && sensitiveName.MatchString(key) {
			text = strings.ReplaceAll(text, value, "[REDACTED]")
		}
	}
	text = credentials.ReplaceAllString(text, "${1}[REDACTED]")
	text = bearer.ReplaceAllString(text, "${1} [REDACTED]")
	return urlAuth.ReplaceAllString(text, "${1}[REDACTED]@")
}

// Excerpt keeps diagnostic context on both sides of a match. The input must
// already be redacted so truncating a credential cannot expose its prefix.
func Excerpt(text string, pos int) string {
	const limit = 800
	if utf8.RuneCountInString(text) <= limit {
		return strings.TrimSpace(text)
	}
	if pos > 0 && utf8.RuneCountInString(text[:pos]) > limit/2 {
		prefix := []rune(text[:pos])
		text = "…" + string(prefix[len(prefix)-limit/4:]) + text[pos:]
	}
	runes := []rune(text)
	return strings.TrimSpace(string(runes[:min(limit, len(runes))])) + "\n...(truncated)"
}
