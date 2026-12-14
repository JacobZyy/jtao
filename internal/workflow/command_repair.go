package workflow

import (
	"context"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/JacobZyy/jtao/internal/verifyenv"
)

// EquivalentCommand derives the only allowed change for a specific diagnostic.
// Never try to prove arbitrary shell programs equivalent with a deny list.
func EquivalentCommand(spec VerifyCommandSpec, failed ReceiptVerifyResult) (VerifyCommandSpec, string, bool) {
	if failed.OK || failed.Receipt == nil || !failed.FailureKind.Repairable() {
		return VerifyCommandSpec{}, "", false
	}
	next := spec
	var key string
	switch failed.FailureKind {
	case verifyenv.MissingEnv, verifyenv.Toolchain:
		// Only a tool's actual installation prefix is admissible. In particular
		// do not accept PATH, GOFLAGS, JAVA_TOOL_OPTIONS, or skip switches.
		var home string
		key, home = missingToolHome(failed.Receipt.OutputExcerpt)
		if _, specified := spec.Env[key]; key == "" || specified {
			return VerifyCommandSpec{}, "", false
		}
		next.Env = maps.Clone(spec.Env)
		if next.Env == nil {
			next.Env = make(map[string]string)
		}
		next.Env[key] = home
	default:
		shell := isShell(spec.Command)
		if shell && failed.Receipt.ExecError == "" {
			words := simpleShellArgv(spec.Args, failed.FailureKind)
			if len(words) == 0 {
				return VerifyCommandSpec{}, "", false
			}
			next.Command, next.Args = words[0], words[1:]
		}
		switch failed.FailureKind {
		case verifyenv.ShellGlob, verifyenv.ShellSyntax:
			if !shell {
				return VerifyCommandSpec{}, "", false
			}
		case verifyenv.MissingCommand:
			// Resolve the same executable using the host PATH, never a
			// model-selected path. Don't replace a project script such as
			// ./test with /bin/test, or a running tool whose child failed.
			if (!shell && failed.Receipt.ExecError == "") ||
				(strings.ContainsRune(next.Command, filepath.Separator) && !filepath.IsAbs(next.Command)) {
				return VerifyCommandSpec{}, "", false
			}
			path, err := exec.LookPath(filepath.Base(next.Command))
			if err != nil || !filepath.IsAbs(path) || path == spec.Command {
				return VerifyCommandSpec{}, "", false
			}
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil || noOp(resolved) || (isShell(resolved) && !isShell(next.Command)) {
				return VerifyCommandSpec{}, "", false
			}
			next.Command = path
		case verifyenv.Offline:
			next.Args = removeOfflineFlag(next.Command, next.Args)
			if next.Args == nil {
				return VerifyCommandSpec{}, "", false
			}
		}
	}
	if noOp(next.Command) || validateVerifySpec(&next) != nil {
		return VerifyCommandSpec{}, "", false
	}
	return next, key, true
}

func noOp(command string) bool {
	switch filepath.Base(command) {
	case "", ".", ":", "true", "false", "echo", "printf", "exit", "return", "noop", "sleep", "env", "eval", "exec":
		return true
	}
	return false
}

func isShell(command string) bool {
	switch filepath.Base(command) {
	case "sh", "zsh", "bash", "dash", "fish", "ksh":
		return true
	}
	return false
}

var toolHomeName = regexp.MustCompile(`\b(JAVA_HOME|GOROOT|MAVEN_HOME|M2_HOME|GRADLE_HOME)\b`)

func missingToolHome(output string) (string, string) {
	key := toolHomeName.FindString(output)
	var binary string
	switch key {
	case "JAVA_HOME":
		binary = "javac"
	case "GOROOT":
		binary = "go"
	case "MAVEN_HOME", "M2_HOME":
		binary = "mvn"
	case "GRADLE_HOME":
		binary = "gradle"
	default:
		return "", ""
	}
	path, err := exec.LookPath(binary)
	if err != nil || !filepath.IsAbs(path) {
		return "", ""
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil || filepath.Base(filepath.Dir(path)) != "bin" || filepath.Base(path) != binary {
		return "", ""
	}
	return key, filepath.Dir(filepath.Dir(path))
}

func removeOfflineFlag(command string, args []string) []string {
	tool := filepath.Base(command)
	maven := tool == "mvn" || tool == "mvnw"
	if !maven && tool != "gradle" && tool != "gradlew" && tool != "cargo" {
		return nil
	}
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--offline" || (maven && arg == "-o") {
			// Never remove a possible option value or the only argument.
			if len(args) == 1 || (i > 0 && strings.HasPrefix(args[i-1], "-") && !strings.Contains(args[i-1], "=") &&
				!slices.Contains([]string{"-q", "--quiet", "-B", "--batch-mode", "-e", "-X"}, args[i-1])) {
				return nil
			}
			return slices.Delete(slices.Clone(args), i, i+1)
		}
	}
	return nil
}

var runGroup = regexp.MustCompile(`^\^?[\w./-]*\([\w./-]+(\|[\w./-]+)*\)[\w./-]*\$?$`)

// A common shell syntax error is an unquoted Go -run grouping. Accept only
// that literal selector, not arbitrary pipes, subshells or malformed scripts.
func goTestGroup(script string) []string {
	words := strings.Fields(script)
	if len(words) < 3 || filepath.Base(words[0]) != "go" || words[1] != "test" || strings.ContainsAny(script, "\r\n") {
		return nil
	}
	group := false
	for i, word := range words {
		if (i > 0 && words[i-1] == "-run" || strings.HasPrefix(word, "-run=")) && runGroup.MatchString(strings.TrimPrefix(word, "-run=")) {
			group = true
		} else if strings.ContainsAny(word, ";&|<>(){}~!#$`\\\"'*?[") {
			return nil
		}
	}
	if !group {
		return nil
	}
	return words
}

// simpleShellArgv recognizes a single literal invocation, including quoted
// selectors. No pipelines, expansion, assignments, extra commands or shell
// options. The host executes words directly, never a model-authored script.
func simpleShellArgv(args []string, kind verifyenv.FailureKind) []string {
	if len(args) != 2 || (args[0] != "-c" && args[0] != "-lc") {
		return nil
	}
	if kind == verifyenv.ShellSyntax {
		return goTestGroup(args[1])
	}
	var words []string
	var word strings.Builder
	var quote rune
	glob := false
	started := false
	flush := func() {
		if started {
			words = append(words, word.String())
			word.Reset()
			started = false
		}
	}
	for _, ch := range args[1] {
		switch {
		case ch == '\n' || ch == '\r' || ch == 0:
			return nil
		case quote != 0 && ch == quote:
			quote = 0
		case quote == '\'':
			word.WriteRune(ch)
		case strings.ContainsRune("$`\\", ch):
			return nil
		case quote != 0:
			word.WriteRune(ch)
		case ch == ' ' || ch == '\t':
			flush()
		case ch == '"' || ch == '\'':
			started, quote = true, ch
		case strings.ContainsRune(";&|<>(){}~!#", ch):
			return nil
		default:
			if strings.ContainsRune("*?[", ch) {
				glob = true
			}
			started = true
			word.WriteRune(ch)
		}
	}
	if quote != 0 || glob != (kind == verifyenv.ShellGlob) {
		return nil
	}
	flush()
	if len(words) == 0 || isShell(words[0]) || strings.ContainsAny(words[0], "=*?[") {
		return nil
	}
	return words
}

// ApplyCommandRepair promotes a guarded, re-executed spec to the node contract
// for later business retries and rebase verification. A submission alone never
// authorizes a spec change. Recheck both immutable receipts and the live claim.
func (s *SQLiteService) ApplyCommandRepair(ctx context.Context, ws string, node *TaskNode, failedID, repairedID, finding string) error {
	if node == nil || node.VerifySpec == nil || node.ExecutionToken == "" {
		return fmt.Errorf("command repair requires an active verification claim")
	}
	return s.persistCommandRepair(ctx, ws, node, nil, failedID, repairedID, finding)
}

// RecordIntegrationRepair retains a rebase recheck without changing the
// already completed node's verification contract or previous evidence.
func (s *SQLiteService) RecordIntegrationRepair(ctx context.Context, ws string, node, gate *TaskNode, failedID, repairedID string) error {
	if node == nil || node.VerifySpec == nil || (node.Status != NodeDone && node.Status != NodeSkipped) ||
		gate == nil || gate.WorkItemID != node.WorkItemID || gate.ExecutionToken == "" {
		return fmt.Errorf("integration recheck requires a completed verification node and an active gate")
	}
	return s.persistCommandRepair(ctx, ws, node, gate, failedID, repairedID, "")
}

func (s *SQLiteService) persistCommandRepair(ctx context.Context, ws string, node, gate *TaskNode, failedID, repairedID, finding string) error {
	failed, err := s.VerifyReceipt(ctx, ws, failedID, *node.VerifySpec)
	if err != nil {
		return err
	}
	next, key, ok := EquivalentCommand(*node.VerifySpec, failed)
	if !ok {
		return fmt.Errorf("no equivalent command for the failed receipt")
	}
	repaired, err := s.VerifyReceipt(ctx, ws, repairedID, next)
	if err != nil {
		return err
	}
	before, after := failed.Receipt, repaired.Receipt
	if after == nil || (!repaired.OK && repaired.FailureKind != verifyenv.Business) ||
		before.WorkItemID != node.WorkItemID || before.NodeID != node.ID || before.RunID == "" ||
		after.WorkItemID != before.WorkItemID || after.NodeID != before.NodeID || after.RunID != before.RunID || after.Cwd != before.Cwd {
		return fmt.Errorf("command repair receipt mismatch")
	}
	db, _, err := s.openDB(ctx, ws)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := recordCommandRepairTx(ctx, tx, ws, failed, after.ID, *node.VerifySpec, next, key); err != nil {
		return err
	}
	if gate != nil {
		var live bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM task_nodes n JOIN task_nodes g ON g.work_item_id = n.work_item_id
			WHERE n.work_item_id = ? AND n.id = ? AND n.status IN ('done','skipped') AND n.verify_spec_json = ?
			AND g.node_kind = 'merge_gate' AND g.status = 'active' AND g.id = ? AND g.execution_token = ?
		)`, node.WorkItemID, node.ID, marshalJSON(node.VerifySpec, "null"), gate.ID, gate.ExecutionToken).Scan(&live)
		if err != nil {
			return err
		}
		if !live {
			return fmt.Errorf("command recheck lost the integration claim or original spec")
		}
		return tx.Commit()
	}
	// Seal the audit and contract together, even if interrupted before the
	// final submission or if the rerun surfaced a real compilation failure.
	handoff := NodeHandoff{Status: "pass", Summary: "host verified repaired command"}
	if !repaired.OK {
		handoff.Status, handoff.Summary = "blocked", repaired.Reason
	}
	handoff.Findings = []string{finding}
	handoff.EvidenceRefs = []string{repairedID, failedID}
	preserveRepairEvidence(node.Handoff, &handoff)
	result, err := tx.ExecContext(ctx, `UPDATE task_nodes SET verify_spec_json = ?, handoff_json = ?, updated_at = ?
		WHERE work_item_id = ? AND id = ? AND status = 'active' AND execution_token = ? AND execution_token <> ''
		AND verify_spec_json = ?`, marshalJSON(next, "null"), marshalJSON(handoff, "null"), s.nowISO(), node.WorkItemID, node.ID, node.ExecutionToken, marshalJSON(node.VerifySpec, "null"))
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("command repair lost the active claim or original spec")
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	node.VerifySpec = &next
	node.Handoff = &handoff
	return nil
}

// Keep the host audit across a later code-fix turn without carrying stale
// blockers, summaries or agent instructions over to the new handoff.
func preserveRepairEvidence(previous, current *NodeHandoff) {
	if previous == nil || current == nil {
		return
	}
	for _, finding := range previous.Findings {
		if strings.HasPrefix(finding, "[command-repair] ") {
			current.Findings = mergeUniqueStrings(current.Findings, []string{finding})
			current.EvidenceRefs = mergeUniqueStrings(current.EvidenceRefs, previous.EvidenceRefs)
		}
	}
}
