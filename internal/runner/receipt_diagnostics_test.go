package runner

import (
	"context"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/verifyenv"
)

func TestReceiptFailureDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		output string
		want   verifyenv.FailureKind
	}{
		{"zsh:1: no matches found: -Dtest=Foo*", verifyenv.ShellGlob},
		{"fish: No matches for wildcard '*.go'. See help wildcards.", verifyenv.ShellGlob},
		{"bash: -c: line 1: syntax error near unexpected token '('", verifyenv.ShellSyntax},
		{"zsh:1: parse error near ')'", verifyenv.ShellSyntax},
		{"sh: 1: Syntax error: Unterminated quoted string", verifyenv.ShellSyntax},
		{"zsh:1: command not found: mvn", verifyenv.MissingCommand},
		{"sh: 1: mvn: not found", verifyenv.MissingCommand},
		{"/bin/bash: line 2: gradle: command not found", verifyenv.MissingCommand},
		{"Error: spawn pnpm ENOENT", verifyenv.MissingCommand},
		{"exec: \"gcc\": executable file not found in $PATH", verifyenv.MissingCommand},
		{"missing required environment variable: JAVA_HOME", verifyenv.MissingEnv},
		{"JAVA_HOME is not set", verifyenv.MissingEnv},
		{"The JAVA_HOME environment variable is not defined correctly", verifyenv.MissingEnv},
		{"sh: line 1: GOROOT: unbound variable", verifyenv.MissingEnv},
		{"No compiler is provided in this environment. Perhaps you are running on a JRE rather than a JDK?", verifyenv.Toolchain},
		{"error: toolchain 'stable' is not installed", verifyenv.Toolchain},
		{"Cannot access central in offline mode and the artifact x has not been downloaded from it before.", verifyenv.Offline},
		{"No cached version of library available for offline mode.", verifyenv.Offline},
		{"attempting to make an HTTP request, but --offline was specified", verifyenv.Offline},
		{"ENOENT: no such file or directory, open 'fixture.json'", verifyenv.Business},
		{"Error: Cannot find module './lib'", verifyenv.Business},
		{"src/main.go:12: syntax error: unexpected if", verifyenv.Business},
		{"compiler: syntax error: missing semicolon", verifyenv.Business},
		{"SyntaxError: Unexpected token ')'", verifyenv.Business},
		{"zsh: no matches found: abc\n--- FAIL: TestShell (0.00s)", verifyenv.Business},
		{"[ERROR] COMPILATION ERROR :\nsh: gcc: not found", verifyenv.Business},
		{"[ERROR] Tests run: 2, Failures: 1, Errors: 0\nzsh: command not found: test", verifyenv.Business},
		{"AssertionError: missing environment variable: PROJECT_ROOT", verifyenv.Business},
		{"FAIL package\nError: spawn go ENOENT", verifyenv.Business},
		{"error TS2304: Cannot find name X\nJAVA_HOME is not set", verifyenv.Business},
		{"exit status 127", verifyenv.Business},
		{"no tests to run", verifyenv.Business},
		{"", verifyenv.Business},
	} {
		got, _ := verifyenv.Classify("", false, tc.output)
		if got != tc.want {
			t.Errorf("Classify(%q) = %s, want %s", tc.output, got, tc.want)
		}
	}
}

func TestReceiptDiagnosticBeforeClippingAndOffload(t *testing.T) {
	const secret = "raw-credential-never-store"
	t.Setenv("CI_API_KEY", secret)
	var offloaded string
	executor := ReceiptExecutor{
		Offload: func(_ context.Context, _, _, _, _, content string) (string, error) {
			offloaded = content
			return "artifact:failure", nil
		},
	}
	out, err := executor.RunAndRecord(t.Context(), ReceiptExecInput{
		WorkspaceRoot: t.TempDir(), Command: "sh",
		Args: []string{"-c", `echo start; printf '%3000s\n' 'log'; printf '%s\n' "$CI_API_KEY" "$MY_TOKEN" 'password=abc123' 'Authorization: Bearer private-key' 'https://user:pw@host/path' 'zsh:1: no matches found: xyz' >&2; exit 1`},
		Env:  []string{"MY_TOKEN=explicit-sensitive"},
	})
	if err != nil || out.Record.FailureKind != verifyenv.ShellGlob || !strings.Contains(out.Record.OutputExcerpt, "no matches found") || offloaded == "" {
		t.Fatalf("missing diagnostic: %+v, %v", out.Record, err)
	}
	for _, raw := range []string{secret, "abc123", "private-key", "user:pw", "explicit-sensitive"} {
		if strings.Contains(offloaded+out.Record.OutputExcerpt, raw) {
			t.Errorf("sensitive output %q leaked", raw)
		}
	}
	if !strings.Contains(out.Result.Stderr, secret) || out.Record.StderrSHA256 != hashText(out.Result.Stderr) {
		t.Fatal("raw process telemetry must remain authentic")
	}
	out, err = executor.RunAndRecord(t.Context(), ReceiptExecInput{
		WorkspaceRoot: t.TempDir(), Command: "sh",
		Args: []string{"-c", `echo 'zsh: no matches found: *'; printf '%3000s\n' 'log'; echo '--- FAIL: TestShell' >&2; exit 1`},
	})
	if err != nil || out.Record.FailureKind != verifyenv.Business || !strings.Contains(out.Record.OutputExcerpt, "TestShell") {
		t.Fatalf("test evidence lost: %+v, %v", out.Record, err)
	}
}
