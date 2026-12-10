package workflow

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestWorkItemPolicyMigrationAndPersistence(t *testing.T) {
	ctx := context.Background()
	t.Setenv("JTAO_STATE_DIR", "")
	t.Setenv("JTAO_REGISTRY_PATH", "")
	ws := t.TempDir()
	dir, err := ResolveWorkflowDir(ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacyDB, err := sql.Open("sqlite", filepath.Join(dir, "workflow.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacyDB.ExecContext(ctx, `
		CREATE TABLE work_items (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			objective TEXT NOT NULL,
			route TEXT NOT NULL DEFAULT 'implement',
			blueprint TEXT NOT NULL DEFAULT 'single',
			status TEXT NOT NULL DEFAULT 'active',
			is_active INTEGER NOT NULL DEFAULT 0,
			baseline_receipt_id TEXT NOT NULL DEFAULT '',
			origin_client TEXT NOT NULL DEFAULT 'unknown',
			origin_session_id TEXT NOT NULL DEFAULT '',
			plan_md_path TEXT NOT NULL DEFAULT '',
			depends_on_json TEXT NOT NULL DEFAULT '[]',
			archived_at TEXT NOT NULL DEFAULT '',
			metadata_json TEXT NOT NULL DEFAULT '{}',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);
		INSERT INTO work_items (id, title, objective, status, is_active, created_at, updated_at)
		VALUES ('legacy', 'Legacy item', 'Keep existing data', 'approved', 1, '2026-01-01', '2026-01-01');
	`)
	_ = legacyDB.Close()
	if err != nil {
		t.Fatal(err)
	}

	svc := NewService()
	t.Cleanup(func() { _ = svc.Close() })
	legacy, err := svc.GetActiveWorkItem(ctx, ws)
	if err != nil || legacy == nil {
		t.Fatalf("load legacy work item: %+v, %v", legacy, err)
	}
	if legacy.Title != "Legacy item" || legacy.Status != WorkApproved ||
		legacy.IsolationMode != IsolationWorktree || legacy.DeliveryMode != DeliveryMergeAndPush ||
		legacy.DeliveryState != "" || legacy.DeliveryRef != "" {
		t.Fatalf("unexpected migrated work item: %+v", legacy.WorkItem)
	}

	created, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: ws,
		Title:         "Release branch",
		IsolationMode: IsolationDirect,
		DeliveryMode:  DeliveryBranchRelease,
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.IsolationMode != IsolationDirect || created.DeliveryMode != DeliveryBranchRelease {
		t.Fatalf("work item did not retain policy: %+v", created.WorkItem)
	}
	db, err := svc.DB(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE work_items SET delivery_state = ?, delivery_ref = ? WHERE id = ?`,
		"released", "refs/heads/release-branch", created.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	items, err := svc.ListWorkItems(ctx, ws, []WorkItemStatus{WorkActive}, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("list created work item: %+v, %v", items, err)
	}
	if item := items[0]; item.ID != created.ID || item.IsolationMode != IsolationDirect ||
		item.DeliveryMode != DeliveryBranchRelease || item.DeliveryState != "released" ||
		item.DeliveryRef != "refs/heads/release-branch" {
		t.Fatalf("unexpected persisted delivery data: %+v", item)
	}
}
