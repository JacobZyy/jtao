package workflow

import (
	"context"
	"fmt"
)

const (
	integrationNodeID  = "integrate"
	IntegratorRole     = "integrator"
	integrationRetries = 2
)

// EnsureIntegrationNode makes a terminal merge gate the sole sink of the Solo DAG.
// Only the gate and its incoming edges are written, preserving prior claims and receipts.
func (s *SQLiteService) EnsureIntegrationNode(ctx context.Context, workspaceRoot, workItemID string, reopenCompleted bool) (string, error) {
	detail, err := s.GetWorkItem(ctx, workspaceRoot, workItemID)
	if err != nil {
		return "", err
	}
	if detail == nil {
		return "", fmt.Errorf("work item not found: %s", workItemID)
	}
	if detail.Status == WorkCancelled {
		return "", fmt.Errorf("work item %s is cancelled", workItemID)
	}

	hasDependent := make(map[string]bool, len(detail.Edges))
	existingIDs := make(map[string]bool, len(detail.Nodes))
	for _, edge := range detail.Edges {
		hasDependent[edge.FromNodeID] = true
	}
	var gate TaskNode
	var leaves []string
	maxOrder := 0
	for _, node := range detail.Nodes {
		existingIDs[node.ID] = true
		maxOrder = max(maxOrder, node.OrderIndex)
		if hasDependent[node.ID] {
			continue
		}
		leaves = append(leaves, node.ID)
		if node.NodeKind == NodeKindMergeGate {
			gate = node
		}
	}
	addGate := gate.ID == ""
	if addGate {
		id := integrationNodeID
		for suffix := 2; existingIDs[id]; suffix++ {
			id = fmt.Sprintf("%s-%d", integrationNodeID, suffix)
		}
		gate = TaskNode{
			ID:           id,
			NodeKind:     NodeKindMergeGate,
			Role:         IntegratorRole,
			Title:        "Integrate worktree",
			Objective:    "Prepare a clean, linear commit history for the host to fast-forward into the primary worktree.",
			CanEditFiles: true,
			OrderIndex:   maxOrder + 1,
			MaxRetries:   integrationRetries,
		}
	}
	var edges []TaskEdge
	for _, leaf := range leaves {
		if leaf != gate.ID {
			edges = append(edges, TaskEdge{FromNodeID: leaf, ToNodeID: gate.ID})
		}
	}
	reopen := (reopenCompleted || len(edges) > 0) && (gate.Status == NodeDone || gate.Status == NodeSkipped)
	if !addGate && !reopen && len(edges) == 0 && gate.MaxRetries >= integrationRetries {
		return gate.ID, nil
	}

	db, err := s.DB(ctx, workspaceRoot)
	if err != nil {
		return "", err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.nowISO()

	var nodes []TaskNode
	if addGate {
		nodes = []TaskNode{gate}
	}
	if err := insertGraphTx(ctx, tx, detail.ID, nodes, edges, now); err != nil {
		return "", err
	}
	if reopen {
		if _, err := tx.ExecContext(ctx, `
			UPDATE task_nodes SET status = ?, execution_token = '', retry_count = 0, updated_at = ?
			WHERE work_item_id = ? AND id = ?
		`, NodePending, now, detail.ID, gate.ID); err != nil {
			return "", err
		}
	}
	if gate.MaxRetries < integrationRetries {
		if _, err := tx.ExecContext(ctx, `
			UPDATE task_nodes SET max_retries = ? WHERE work_item_id = ? AND id = ?
		`, integrationRetries, detail.ID, gate.ID); err != nil {
			return "", err
		}
	}
	status := detail.Status
	if (addGate || reopen) && status == WorkDone {
		status = WorkExecuting
	}
	if _, err := tx.ExecContext(ctx, `UPDATE work_items SET status = ?, updated_at = ? WHERE id = ? AND status != 'cancelled'`, status, now, detail.ID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if detail.PlanMDPath != "" {
		_, _, _ = s.ExportMarkdown(ctx, workspaceRoot, detail.ID)
	}
	return gate.ID, nil
}
