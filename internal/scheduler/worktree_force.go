package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

type ForceRemoveRequest struct {
	WorkspacePath string `json:"workspacePath"`
	WorkItemID    string `json:"workItemId"`
	RunID         string `json:"runId"`
	NodeID        string `json:"nodeId,omitempty"`
	Path          string `json:"path"`
	ExpectedHead  string `json:"expectedHead"`
	Confirm       bool   `json:"confirm"`
}

type ForceRemoveResult struct {
	Removed    int    `json:"removed"`
	FreedBytes int64  `json:"freedBytes"`
	Path       string `json:"path"`
}

// Decode only the selected handle. Preserve unknown fields and sibling nodes.
func (q ForceRemoveRequest) selectedHandle(mode, raw string) (runner.WorktreeHandle, string, error) {
	var h runner.WorktreeHandle
	var nodes map[string]json.RawMessage
	data := []byte(raw)
	owner := q.RunID
	switch {
	case mode == "team" && strings.TrimSpace(q.NodeID) != "":
		if err := json.Unmarshal(data, &nodes); err != nil {
			return h, "", errors.New("invalid-handle")
		}
		data = nodes[q.NodeID]
		owner += "-" + q.NodeID
	case mode == "solo" && q.NodeID == "":
	default:
		return h, "", errors.New("node-mismatch")
	}
	if json.Unmarshal(data, &h) != nil || !h.Enabled || h.Path != q.Path {
		return h, "", errors.New("handle-mismatch")
	}
	if h.OwnerRunID != owner {
		return h, "", errors.New("owner-mismatch")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return h, "", err
	}
	fields["path"], fields["workspacePath"] = json.RawMessage(`""`), json.RawMessage(`""`)
	updated, err := json.Marshal(fields)
	if err == nil && mode == "team" {
		nodes[q.NodeID] = updated
		updated, err = json.Marshal(nodes)
	}
	if err != nil {
		return h, "", errors.New("invalid-handle")
	}
	return h, string(updated), nil
}

// ForceRemoveWorktree accepts the server's registry snapshot separately from
// the untrusted request. Only the handle loaded under lease reaches Git.
func ForceRemoveWorktree(ctx context.Context, wf *workflow.SQLiteService, roots []string, q ForceRemoveRequest) (ForceRemoveResult, error) {
	var out ForceRemoveResult
	if !q.Confirm {
		return out, errors.New("confirmation-required")
	}
	if !filepath.IsAbs(q.WorkspacePath) || !slices.Contains(roots, q.WorkspacePath) {
		return out, errors.New("unknown-workspace")
	}
	if strings.TrimSpace(q.WorkItemID) == "" || strings.TrimSpace(q.RunID) == "" || q.Path == "" || q.ExpectedHead == "" {
		return out, errors.New("missing-fields")
	}
	dir, err := workflow.ResolveWorkflowDir(q.WorkspacePath)
	if err != nil {
		return out, errors.New("invalid-workspace")
	}
	if info, err := os.Lstat(filepath.Join(dir, "workflow.db")); err != nil || !info.Mode().IsRegular() {
		return out, errors.New("no-workflow-database")
	}
	db, err := wf.DB(ctx, q.WorkspacePath)
	if err != nil {
		return out, errors.New("database-error")
	}
	key := "workitem:" + q.WorkItemID
	if code := workerConflict(ctx, db, key, q.WorkItemID); code != "" {
		return out, errors.New(code)
	}
	lease, err := AcquireLease(ctx, db, key, newRunID("force-remove"))
	if err != nil {
		return out, errors.New("active-lease")
	}
	defer lease.Release()
	var mode, raw, workStatus, archivedAt, targetRunStatus string
	err = db.QueryRowContext(ctx, `SELECT r.mode,r.worktree_json,w.status,w.archived_at,r.status
        FROM runs r JOIN work_items w ON w.id=r.work_item_id
        WHERE r.id=? AND w.id=?`, q.RunID, q.WorkItemID).
		Scan(&mode, &raw, &workStatus, &archivedAt, &targetRunStatus)
	if err != nil {
		return out, errors.New("run-mismatch")
	}
	if workStatus != "done" && workStatus != "cancelled" {
		return out, errors.New("not-terminal")
	}
	if workStatus != "cancelled" && archivedAt == "" && targetRunStatus != "done" {
		return out, errors.New("run-not-terminal")
	}
	h, updated, err := q.selectedHandle(mode, raw)
	if err != nil {
		return out, err
	}

	// Stage the CAS under the integration lock. Keep SQLite's write lock until
	// Git exits. Client disconnects must not roll back a successful removal.
	var tx *sql.Tx
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	guard := func() error {
		var err error
		tx, err = db.BeginTx(context.WithoutCancel(ctx), nil)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE runs SET worktree_json=? WHERE id=? AND work_item_id=? AND mode=? AND worktree_json=?
 AND EXISTS(SELECT 1 FROM run_leases WHERE lease_key=? AND run_id=? AND julianday(expires_at)>julianday('now'))
 AND EXISTS(SELECT 1 FROM work_items w WHERE w.id=? AND w.status=?
    AND (w.status='cancelled' OR w.archived_at!='' OR runs.status='done'))
 AND NOT EXISTS(SELECT 1 FROM runs WHERE work_item_id=? AND status NOT IN ('done','cancelled','failed','blocked','stopped','crashed','merge_pending'))
 AND NOT EXISTS(SELECT 1 FROM run_leases l JOIN runs r ON r.id=l.run_id WHERE r.work_item_id=? AND julianday(l.expires_at)>julianday('now'))
 AND NOT EXISTS(SELECT 1 FROM run_turns t JOIN runs r ON r.id=t.run_id WHERE r.work_item_id=? AND t.phase_state='started')`,
			updated, q.RunID, q.WorkItemID, mode, raw, key, lease.runID, q.WorkItemID, workStatus, q.WorkItemID, q.WorkItemID, q.WorkItemID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.New("state-changed")
		}
		return nil
	}
	size, code, err := h.ForceRemoveOwned(ctx, q.WorkspacePath, q.ExpectedHead, guard)
	if code != "" {
		return out, errors.New(code)
	}
	if err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return out, errors.New("persistence-failed")
	}
	return ForceRemoveResult{Removed: 1, FreedBytes: size, Path: h.Path}, nil
}

// An expired lease can still have a live local worker. Check before takeover.
func workerConflict(ctx context.Context, db *sql.DB, key, id string) string {
	rows, err := db.QueryContext(ctx, `SELECT owner_pid,owner_identity,hostname,expires_at FROM run_leases WHERE lease_key=? OR run_id IN (SELECT id FROM runs WHERE work_item_id=?)`, key, id)
	if err != nil {
		return "lease-check-failed"
	}
	defer rows.Close()
	host, _ := os.Hostname()
	for rows.Next() {
		var info LeaseInfo
		if rows.Scan(&info.OwnerPID, &info.OwnerIdentity, &info.Hostname, &info.ExpiresAt) != nil {
			return "lease-check-failed"
		}
		if isLeaseLive(info) {
			return "active-lease"
		}
		if info.Hostname == host && runner.IsProcessOwnerAlive(info.OwnerPID, info.OwnerIdentity) {
			return "live-worker"
		}
	}
	if rows.Err() != nil {
		return "lease-check-failed"
	}
	return ""
}
