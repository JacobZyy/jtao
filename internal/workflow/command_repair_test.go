package workflow

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/verifyenv"
)

func TestVerificationFailuresRespectReceiptBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		output   string
		kind     verifyenv.FailureKind
		decision AdvanceDecision
		retries  int
	}{
		{"shell", "zsh: no matches found: -Dtest=*", verifyenv.ShellGlob, DecisionBlocked, 0},
		{"environment", "missing environment variable: JAVA_HOME", verifyenv.MissingEnv, DecisionBlocked, 0},
		{"command", "sh: 1: mvn: not found", verifyenv.MissingCommand, DecisionBlocked, 0},
		{"offline", "Cannot access repo in offline mode", verifyenv.Offline, DecisionBlocked, 0},
		{"assertion", "--- FAIL: TestThing\nzsh: no matches found: -Dtest=*", verifyenv.Business, DecisionRetry, 1},
		{"compile", "main.go:27: undefined: f", verifyenv.Business, DecisionRetry, 1},
		{"timeout", "zsh: command not found: mvn", verifyenv.Timeout, DecisionRetry, 1},
		{"bad-args", "zsh: command not found: mvn", "", DecisionBlocked, 0},
		{"bad-env", "AssertionError", "", DecisionBlocked, 0},
		{"expected", "zsh: command not found: mvn", "", DecisionCompleted, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, ws := t.Context(), t.TempDir()
			svc := NewService()
			defer svc.Close()
			spec := VerifyCommandSpec{Command: "tool", Args: []string{"test"}}
			if tc.name == "expected" {
				spec.ExpectedExitCode = 1
			}
			item, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
				WorkspaceRoot: ws, Title: "receipt", Nodes: []TaskNode{{ID: "check", VerifySpec: &spec, MaxRetries: 2}},
			})
			if err != nil {
				t.Fatal(err)
			}
			claim, err := svc.ClaimNode(ctx, ws, item.ID, "check")
			if err != nil {
				t.Fatal(err)
			}
			r := ExecutionReceipt{WorkItemID: item.ID, NodeID: "check", Command: spec.Command, Args: spec.Args, Cwd: ws, ExitCode: 1,
				TimedOut: tc.name == "timeout", OutputExcerpt: tc.output + "\nAPI_TOKEN=hidden-value"}
			if tc.name == "bad-args" {
				r.Args = []string{"echo"}
			}
			if tc.name == "bad-env" {
				r.EnvSHA256 = "untrusted"
			}
			saved, err := svc.RecordReceipt(ctx, ws, r)
			if err != nil {
				t.Fatal(err)
			}
			sealed, err := svc.VerifyReceipt(ctx, ws, saved.ID, spec)
			if err != nil || sealed.FailureKind != tc.kind || strings.Contains(sealed.Reason, "hidden-value") {
				t.Fatalf("seal = %+v, err %v", sealed, err)
			}
			if tc.kind != "" && !strings.Contains(sealed.Reason, tc.output) {
				t.Errorf("missing output: %s", sealed.Reason)
			}
			result, err := svc.SubmitNodeResult(ctx, SubmitNodeResultInput{
				WorkspaceRoot: ws, WorkItemID: item.ID, NodeID: "check", ExecutionToken: claim.ExecutionToken, ReceiptID: saved.ID,
			})
			if err != nil || result.Decision != tc.decision || result.Node.RetryCount != tc.retries ||
				strings.Contains(result.Reason, "hidden-value") {
				t.Fatalf("result = %+v, err %v", result, err)
			}
		})
	}
}

func TestEquivalentCommandKeepsVerificationScope(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		args []string
		kind verifyenv.FailureKind
		want []string // nil means no safe equivalent
	}{
		{"zsh", []string{"-lc", "mvn -Dtest=Foo*,Bar* -pl 'my module' test"}, verifyenv.ShellGlob, []string{"mvn", "-Dtest=Foo*,Bar*", "-pl", "my module", "test"}},
		{"fish", []string{"-c", "go test -run 'TestA|TestB' -race ./... Test*"}, verifyenv.ShellGlob, []string{"go", "test", "-run", "TestA|TestB", "-race", "./...", "Test*"}},
		{"mvn", []string{"-o", "test", "-Dtest=Foo,Bar"}, verifyenv.Offline, []string{"mvn", "test", "-Dtest=Foo,Bar"}},
		{"./mvnw", []string{"-Dtest=Foo*,Bar*", "--offline", "test"}, verifyenv.Offline, []string{"./mvnw", "-Dtest=Foo*,Bar*", "test"}},
		{"cargo", []string{"test", "--offline", "--test", "core"}, verifyenv.Offline, []string{"cargo", "test", "--test", "core"}},
		{"gradle", []string{"--offline", "check"}, verifyenv.Offline, []string{"gradle", "check"}},
		{"bash", []string{"-c", "go test -race -run ^Test(Foo|Bar)$ ./..."}, verifyenv.ShellSyntax, []string{"go", "test", "-race", "-run", "^Test(Foo|Bar)$", "./..."}},
		{"sh", []string{"-c", "go test -run=Test(Foo|Bar) ./..."}, verifyenv.ShellSyntax, []string{"go", "test", "-run=Test(Foo|Bar)", "./..."}},
		{"sh", []string{"-c", "go test -run Test(Foo|Bar) || true"}, verifyenv.ShellSyntax, nil},
		{"sh", []string{"-c", "go test -run $(echo foo)"}, verifyenv.ShellSyntax, nil},
		{"mvn", []string{"-Dtest", "-o", "test"}, verifyenv.Offline, nil},
		{"mvn", []string{"test", "--", "-o"}, verifyenv.Offline, nil},
		{"go", []string{"test", "-o", "output"}, verifyenv.Offline, nil},
		{"mvn", []string{"-o", "test"}, verifyenv.Business, nil},
		{"mvn", []string{"-o", "test"}, verifyenv.Timeout, nil},
		{"./test", []string{"all"}, verifyenv.MissingCommand, nil},
		{"sh", []string{"-c", "./test all"}, verifyenv.MissingCommand, nil},
		{"go", []string{"test", "./..."}, verifyenv.MissingCommand, nil},
		{"sh", []string{"-c", "mvn -o test && go test ./..."}, verifyenv.Offline, nil},
		{"zsh", []string{"-c", "mvn test -Dtest=*; true"}, verifyenv.ShellGlob, nil},
		{"zsh", []string{"-c", "mvn test -Dtest=* || echo ok"}, verifyenv.ShellGlob, nil},
		{"zsh", []string{"-c", "echo go test *"}, verifyenv.ShellGlob, nil},
		{"zsh", []string{"-c", "sh -c 'true' *"}, verifyenv.ShellGlob, nil},
		{"zsh", []string{"-c", "go test $(echo ./...) *"}, verifyenv.ShellGlob, nil},
		{"zsh", []string{"-c", "GOFLAGS=-short go test *"}, verifyenv.ShellGlob, nil},
		{"zsh", []string{"-c", "go test * > /dev/null"}, verifyenv.ShellGlob, nil},
		{"zsh", []string{"-c", "go test *", "other"}, verifyenv.ShellGlob, nil},
		{"zsh", []string{"-c", "go test *\ntrue"}, verifyenv.ShellGlob, nil},
	} {
		spec := VerifyCommandSpec{Command: tc.cmd, Args: tc.args, Env: map[string]string{"HOME": "fixed"}, CwdRel: "sub", ExpectedExitCode: 7}
		before := slices.Clone(spec.Args)
		got, key, ok := EquivalentCommand(spec, ReceiptVerifyResult{Receipt: &ExecutionReceipt{}, FailureKind: tc.kind})
		if ok != (tc.want != nil) || (ok && (!slices.Equal(append([]string{got.Command}, got.Args...), tc.want) ||
			got.CwdRel != spec.CwdRel || got.ExpectedExitCode != spec.ExpectedExitCode || key != "" || !maps.Equal(got.Env, spec.Env))) || !slices.Equal(before, spec.Args) {
			t.Errorf("%s %q (%s) -> %+v, ok=%v, want %q", tc.cmd, tc.args, tc.kind, got, ok, tc.want)
		}
	}
}

func TestApplyRepairRequiresMatchingReceiptsAndClaim(t *testing.T) {
	ctx, ws := t.Context(), t.TempDir()
	svc := NewService()
	defer svc.Close()
	spec := VerifyCommandSpec{Command: "mvn", Args: []string{"-o", "test", "-Dtest=A,B"}}
	item, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{WorkspaceRoot: ws, Title: "repair", Nodes: []TaskNode{{ID: "build", VerifySpec: &spec}}})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimNode(ctx, ws, item.ID, "build")
	if err != nil {
		t.Fatal(err)
	}
	save := func(rec ExecutionReceipt) string {
		t.Helper()
		saved, err := svc.RecordReceipt(ctx, ws, rec)
		if err != nil {
			t.Fatal(err)
		}
		return saved.ID
	}
	before := ExecutionReceipt{WorkItemID: item.ID, NodeID: "build", RunID: "run", Command: "mvn", Cwd: ws, Args: spec.Args, ExitCode: 1, OutputExcerpt: "Cannot access central in offline mode"}
	failed := save(before)
	after := ExecutionReceipt{WorkItemID: item.ID, NodeID: "build", RunID: "run", Command: "mvn", Cwd: ws, Args: spec.Args[1:]}
	for _, alter := range []func(*ExecutionReceipt){
		func(r *ExecutionReceipt) { r.Command = "true" },
		func(r *ExecutionReceipt) { r.Args = []string{"test", "-Dtest=A"} },
		func(r *ExecutionReceipt) { r.EnvSHA256 = "unexpected" },
		func(r *ExecutionReceipt) { r.Cwd += "/sub" },
		func(r *ExecutionReceipt) { r.RunID = "other-run" },
		func(r *ExecutionReceipt) { r.NodeID = "other-node" },
		func(r *ExecutionReceipt) { r.WorkItemID = "other-item" },
	} {
		bad := after
		alter(&bad)
		if err := svc.ApplyCommandRepair(ctx, ws, &claim.Node, failed, save(bad), "audit"); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	real := save(after)
	if checked, err := svc.VerifyReceipt(ctx, ws, real, spec); err != nil || checked.OK {
		t.Fatal("changed argv must not satisfy original seal")
	}
	stale := claim.Node
	stale.ExecutionToken = "stale"
	if err := svc.ApplyCommandRepair(ctx, ws, &stale, failed, real, "[command-repair] audit"); err == nil {
		t.Fatal("stale claim accepted")
	}
	if err := svc.ApplyCommandRepair(ctx, ws, &claim.Node, failed, real, "[command-repair] audit"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(claim.Node.VerifySpec.Args, after.Args) {
		t.Fatalf("repair missing: %+v", claim.Node)
	}
}
