package workflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/JacobZyy/jtao/internal/verifyenv"
)

// RecordReceipt stores an immutable local command execution receipt in SQLite
// and writes an audit JSON sidecar under <workflowDir>/receipts/.
func (s *SQLiteService) RecordReceipt(ctx context.Context, workspaceRoot string, r ExecutionReceipt) (ExecutionReceipt, error) {
	if strings.TrimSpace(r.Command) == "" {
		return ExecutionReceipt{}, fmt.Errorf("receipt command is required")
	}
	if strings.TrimSpace(r.Cwd) == "" {
		return ExecutionReceipt{}, fmt.Errorf("receipt cwd is required")
	}

	db, wfDir, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return ExecutionReceipt{}, err
	}

	if strings.TrimSpace(r.ID) == "" {
		r.ID = newToken("receipt")
	}
	if !strings.HasPrefix(r.ID, "receipt:") {
		r.ID = "receipt:" + r.ID
	}
	if strings.TrimSpace(r.CreatedAt) == "" {
		r.CreatedAt = s.nowISO()
	}
	absCwd, err := filepath.Abs(r.Cwd)
	if err == nil {
		r.Cwd = absCwd
	}

	timedOutInt := 0
	if r.TimedOut {
		timedOutInt = 1
	}
	r.ExecError = verifyenv.Redact(r.ExecError, nil)
	r.OutputExcerpt = verifyenv.Redact(r.OutputExcerpt, nil)
	if r.FailureKind == "" && (r.ExitCode != 0 || r.TimedOut || r.ExecError != "") {
		r.FailureKind, _ = verifyenv.Classify(r.ExecError, r.TimedOut, r.OutputExcerpt)
	}

	_, err = db.ExecContext(ctx, `
		INSERT INTO execution_receipts (
			id, work_item_id, node_id, run_id, command, args_json, env_sha256, cwd,
			exit_code, timed_out, duration_ms, stdout_sha256, stderr_sha256,
			output_excerpt, failure_kind, artifact_ref, exec_error, tree_hash, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		r.ID, r.WorkItemID, r.NodeID, r.RunID, r.Command, marshalJSON(r.Args, "[]"), r.EnvSHA256, r.Cwd,
		r.ExitCode, timedOutInt, r.DurationMs, r.StdoutSHA256, r.StderrSHA256,
		r.OutputExcerpt, r.FailureKind, r.ArtifactRef, r.ExecError, r.TreeHash, r.CreatedAt,
	)
	if err != nil {
		return ExecutionReceipt{}, fmt.Errorf("insert execution_receipts: %w", err)
	}

	// Best-effort audit JSON sidecar for human inspection.
	safeName := strings.ReplaceAll(r.ID, ":", "_") + ".json"
	if raw, err := json.MarshalIndent(r, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(wfDir, "receipts", safeName), append(raw, '\n'), 0o644)
	}

	return r, nil
}

// GetReceipt loads a recorded execution receipt by ID.
func (s *SQLiteService) GetReceipt(ctx context.Context, workspaceRoot, receiptID string) (*ExecutionReceipt, error) {
	db, _, err := s.openDB(ctx, workspaceRoot)
	if err != nil {
		return nil, err
	}
	var r ExecutionReceipt
	var argsJSON string
	var timedOutInt int
	err = db.QueryRowContext(ctx, `
		SELECT id, work_item_id, node_id, run_id, command, args_json, env_sha256, cwd,
		       exit_code, timed_out, duration_ms, stdout_sha256, stderr_sha256,
		       output_excerpt, failure_kind, artifact_ref, exec_error, tree_hash, created_at
		FROM execution_receipts WHERE id = ?
	`, strings.TrimSpace(receiptID)).Scan(
		&r.ID, &r.WorkItemID, &r.NodeID, &r.RunID, &r.Command, &argsJSON, &r.EnvSHA256, &r.Cwd,
		&r.ExitCode, &timedOutInt, &r.DurationMs, &r.StdoutSHA256, &r.StderrSHA256,
		&r.OutputExcerpt, &r.FailureKind, &r.ArtifactRef, &r.ExecError, &r.TreeHash, &r.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.Args = unmarshalStrings(argsJSON)
	r.TimedOut = timedOutInt != 0
	return &r, nil
}

// VerifyReceipt validates that receiptID exists, ran the exact command/args/env,
// and produced the expected exit code without timing out.
func (s *SQLiteService) VerifyReceipt(ctx context.Context, workspaceRoot, receiptID string, spec VerifyCommandSpec) (ReceiptVerifyResult, error) {
	ref := strings.TrimSpace(receiptID)
	if !strings.HasPrefix(ref, "receipt:") {
		return ReceiptVerifyResult{OK: false, Reason: fmt.Sprintf("invalid receipt reference %q: must start with receipt:", receiptID)}, nil
	}

	r, err := s.GetReceipt(ctx, workspaceRoot, ref)
	if err != nil {
		return ReceiptVerifyResult{}, err
	}
	if r == nil {
		return ReceiptVerifyResult{OK: false, Reason: fmt.Sprintf("receipt not found: %s", ref)}, nil
	}
	if r.Command != spec.Command {
		return ReceiptVerifyResult{OK: false, Reason: fmt.Sprintf("receipt command mismatch: expected %q, got %q", spec.Command, r.Command), Receipt: r}, nil
	}
	if !slices.Equal(spec.Args, r.Args) {
		return ReceiptVerifyResult{Reason: "receipt args mismatch", Receipt: r}, nil
	}
	env, err := verifyenv.Entries(spec.Env)
	if err != nil {
		return ReceiptVerifyResult{}, err
	}
	if r.EnvSHA256 != verifyenv.Digest(env) {
		return ReceiptVerifyResult{OK: false, Reason: "receipt env mismatch", Receipt: r}, nil
	}
	if r.ExecError == "" && !r.TimedOut && r.ExitCode == spec.ExpectedExitCode {
		return ReceiptVerifyResult{OK: true, Receipt: r}, nil
	}

	// Legacy receipts lack failure_kind. Never diagnose until the exact argv
	// and environment have been authenticated, and never rewrite a timeout.
	kind := r.FailureKind
	excerpt := verifyenv.Redact(r.OutputExcerpt, env)
	if kind == "" || r.TimedOut || r.ExecError != "" {
		kind, _ = verifyenv.Classify(r.ExecError, r.TimedOut, excerpt)
	}
	reason := fmt.Sprintf("receipt exit code mismatch: expected %d, got %d", spec.ExpectedExitCode, r.ExitCode)
	if r.ExecError != "" {
		reason = verifyenv.Redact(strings.TrimSpace(r.ExecError), env)
	} else if r.TimedOut {
		reason = "receipt command timed out"
	}
	if excerpt = verifyenv.Excerpt(excerpt, 0); excerpt != "" && excerpt != reason {
		reason += "\nOutputExcerpt: " + excerpt
	}
	return ReceiptVerifyResult{Reason: fmt.Sprintf("[%s] %s", kind, reason), FailureKind: kind, Receipt: r}, nil
}

// CompareBaseline applies only to a verified final command. Keep the original
// failed receipt immutable so standalone receipt checks still report its exit.
func (s *SQLiteService) CompareBaseline(ctx context.Context, ws, baseline string, spec VerifyCommandSpec, result ReceiptVerifyResult) ReceiptVerifyResult {
	if baseline == "" || result.FailureKind != verifyenv.Business || spec.ExpectedExitCode != 0 || result.Receipt == nil || result.Receipt.ID == baseline || result.Receipt.ExitCode != 1 {
		return result
	}
	base, err := s.VerifyReceipt(ctx, ws, baseline, spec)
	if err != nil || base.Receipt == nil || (!base.OK && (base.FailureKind != verifyenv.Business || base.Receipt.ExitCode != 1)) {
		return result
	}
	before := base.Receipt.OutputExcerpt
	if !base.OK && before == "" {
		return result
	}
	if base.OK {
		// A successful baseline cannot excuse any failure, even if its output
		// contains failed attempts followed by successful retries.
		before = ""
	}
	if pass, msg := verifyenv.RegressionDiff(before, result.Receipt.OutputExcerpt, base.Receipt.Cwd, result.Receipt.Cwd); msg != "" {
		result.OK = pass
		result.Reason = msg
		if pass {
			result.FailureKind = ""
		}
	}
	return result
}
