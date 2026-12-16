package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// RequeueApprovals yields the current gate claim (if any) and retains the
// previous handoffs, audit trail and remediation budgets across tree changes.
func (s *SQLiteService) RequeueApprovals(ctx context.Context, root, id string, gate *ClaimedCommand, approvals []TaskNode) error {
	if gate != nil && strings.TrimSpace(gate.ExecutionToken) == "" {
		return fmt.Errorf("approval refresh gate %s missing execution token", gate.Node.ID)
	}
	for _, n := range approvals {
		if (n.NodeKind != NodeKindVerify && n.NodeKind != NodeKindReview) || (n.Status != NodeDone && n.Status != NodeSkipped) || strings.TrimSpace(n.ExecutionToken) != "" {
			return fmt.Errorf("invalid approval node %s", n.ID)
		}
	}
	db, _, err := s.openDB(ctx, root)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.nowISO()
	res, err := tx.ExecContext(ctx, `
		UPDATE work_items SET status = ?, updated_at = ?
		WHERE id = ? AND status IN ('active', 'approved', 'executing', 'blocked', 'done') AND COALESCE(archived_at, '') = ''
	`, string(WorkExecuting), now, id)
	if err != nil {
		return err
	}
	if count, err := res.RowsAffected(); err != nil || count != 1 {
		return fmt.Errorf("work item %s cannot requeue approvals", id)
	}
	if gate != nil {
		res, err := tx.ExecContext(ctx, "UPDATE task_nodes SET status='pending',execution_token='',updated_at=? WHERE work_item_id=? AND id=? AND status=? AND COALESCE(execution_token,'')=? AND updated_at=?", now, id, gate.Node.ID, string(NodeActive), gate.ExecutionToken, gate.Node.UpdatedAt)
		if err != nil {
			return err
		}
		if count, err := res.RowsAffected(); err != nil || count != 1 {
			return fmt.Errorf("approval refresh lost node %s", gate.Node.ID)
		}
	}
	for _, n := range approvals {
		res, err := tx.ExecContext(ctx, "UPDATE task_nodes SET status='pending',execution_token='',updated_at=? WHERE work_item_id=? AND id=? AND status=? AND status IN ('done','skipped') AND COALESCE(execution_token,'')='' AND updated_at=?", now, id, n.ID, string(n.Status), n.UpdatedAt)
		if err != nil {
			return err
		}
		if count, err := res.RowsAffected(); err != nil || count != 1 {
			return fmt.Errorf("approval refresh lost node %s", n.ID)
		}
	}
	return tx.Commit()
}

// RecordIntegrationVerification attaches a newly sealed upstream receipt
// without consuming the integrator's execution token. It reads and merges the
// current persisted state inside a transaction and rejects stale snapshots via CAS.
func (s *SQLiteService) RecordIntegrationVerification(ctx context.Context, root, id string, n TaskNode, check ReceiptVerifyResult) error {
	r := check.Receipt
	if !check.OK || r == nil || r.WorkItemID != id || r.NodeID != n.ID || r.TreeHash == "" || n.NodeKind != NodeKindVerify || n.Handoff == nil {
		return fmt.Errorf("invalid integration verification for %s", n.ID)
	}
	db, _, err := s.openDB(ctx, root)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var wiStatus WorkItemStatus
	var archivedAt string
	if err := tx.QueryRowContext(ctx, `SELECT status, COALESCE(archived_at, '') FROM work_items WHERE id = ?`, id).Scan(&wiStatus, &archivedAt); err != nil {
		return fmt.Errorf("load work item %s: %w", id, err)
	}
	if archivedAt != "" || !IsRetryableWorkItemStatus(wiStatus) {
		return fmt.Errorf("work item %s (status=%s) cannot record integration verification", id, wiStatus)
	}

	var curStatusStr, curToken, curHandoffRaw, curEvidenceRaw, curUpdatedAt string
	err = tx.QueryRowContext(ctx, `
		SELECT status, COALESCE(execution_token, ''), handoff_json, evidence_refs_json, updated_at
		FROM task_nodes
		WHERE work_item_id = ? AND id = ? AND node_kind = ?
	`, id, n.ID, string(NodeKindVerify)).Scan(&curStatusStr, &curToken, &curHandoffRaw, &curEvidenceRaw, &curUpdatedAt)
	if err != nil {
		return fmt.Errorf("verify approval %s not found: %w", n.ID, err)
	}
	curStatus := NodeStatus(curStatusStr)
	if (curStatus != NodeDone && curStatus != NodeSkipped) || curToken != "" {
		return fmt.Errorf("verify approval %s is no longer settled (status=%s)", n.ID, curStatus)
	}
	if curUpdatedAt != n.UpdatedAt || curStatus != n.Status {
		return fmt.Errorf("verify approval %s changed concurrently (stale updatedAt)", n.ID)
	}
	if curHandoffRaw == "" || curHandoffRaw == "null" {
		return fmt.Errorf("verify approval %s missing persisted handoff", n.ID)
	}
	var curHandoff NodeHandoff
	if err := json.Unmarshal([]byte(curHandoffRaw), &curHandoff); err != nil {
		return fmt.Errorf("decode persisted handoff for %s: %w", n.ID, err)
	}
	curRefs := unmarshalStrings(curEvidenceRaw)
	if marshalJSON(&curHandoff, "null") != marshalJSON(n.Handoff, "null") || !slices.Equal(curRefs, n.EvidenceRefs) {
		return fmt.Errorf("verify approval %s changed concurrently", n.ID)
	}

	refs := []string{r.ID}
	curHandoff.TreeHash = r.TreeHash
	curHandoff.EvidenceRefs = mergeUniqueStrings(curHandoff.EvidenceRefs, refs)
	mergedRefs := mergeUniqueStrings(curRefs, refs)

	res, err := tx.ExecContext(ctx, `
		UPDATE task_nodes
		SET handoff_json = ?, evidence_refs_json = ?, updated_at = ?
		WHERE work_item_id = ? AND id = ? AND status = ? AND COALESCE(execution_token, '') = ''
		  AND node_kind = ? AND updated_at = ? AND handoff_json = ? AND evidence_refs_json = ?
	`, marshalJSON(&curHandoff, "null"), marshalJSON(mergedRefs, "[]"), s.nowISO(),
		id, n.ID, string(curStatus), string(NodeKindVerify), curUpdatedAt, curHandoffRaw, curEvidenceRaw)
	if err != nil {
		return err
	}
	if count, err := res.RowsAffected(); err != nil || count != 1 {
		return fmt.Errorf("verify approval %s changed", n.ID)
	}
	return tx.Commit()
}
