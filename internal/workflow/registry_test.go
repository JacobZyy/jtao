package workflow

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspaceRegistryAutoRegisterAndScan(t *testing.T) {
	ctx := context.Background()
	regPath := filepath.Join(t.TempDir(), "workspaces.json")
	t.Setenv("JTAO_REGISTRY_PATH", regPath)

	svc := NewService()
	defer svc.Close()

	root := t.TempDir()
	repoA := filepath.Join(root, "group-a", "repo-a")
	repoB := filepath.Join(root, "group-b", "repo-b")
	ignored := filepath.Join(root, "node_modules", "ignored-repo")
	emptyRepo := filepath.Join(root, "empty-repo")
	for _, dir := range []string{repoA, repoB, ignored, emptyRepo} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// CreateWorkItem auto-registers repoA.
	if _, err := svc.CreateWorkItem(ctx, CreateWorkItemInput{
		WorkspaceRoot: repoA,
		ID:            "wi-a",
		Title:         "Task A",
		Objective:     "Objective A",
	}); err != nil {
		t.Fatalf("CreateWorkItem repoA: %v", err)
	}

	listed, err := ListRegisteredWorkspaces()
	if err != nil {
		t.Fatalf("ListRegisteredWorkspaces: %v", err)
	}
	if len(listed) != 1 || listed[0] != repoA {
		t.Fatalf("expected only repoA registered, got %v", listed)
	}

	// Registering an uninitialized directory must not surface in ListRegisteredWorkspaces.
	if err := RegisterWorkspace(emptyRepo); err != nil {
		t.Fatalf("RegisterWorkspace emptyRepo: %v", err)
	}
	listed, err = ListRegisteredWorkspaces()
	if err != nil {
		t.Fatalf("ListRegisteredWorkspaces after emptyRepo: %v", err)
	}
	if len(listed) != 1 || listed[0] != repoA {
		t.Fatalf("expected emptyRepo filtered out, got %v", listed)
	}

	// Create workflow.db under repoB and under ignored node_modules dir directly to test ScanWorkspaces.
	for _, dir := range []string{repoB, ignored} {
		dbFile := filepath.Join(dir, ".jtao", "workflow", "workflow.db")
		if err := os.MkdirAll(filepath.Dir(dbFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dbFile, []byte{}, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	found, err := ScanWorkspaces(root, 4)
	if err != nil {
		t.Fatalf("ScanWorkspaces: %v", err)
	}
	if len(found) != 2 || found[0] != repoA || found[1] != repoB {
		t.Fatalf("expected [repoA, repoB] and node_modules skipped, got %v", found)
	}

	listed, err = ListRegisteredWorkspaces()
	if err != nil {
		t.Fatalf("ListRegisteredWorkspaces after scan: %v", err)
	}
	if len(listed) != 2 || listed[0] != repoA || listed[1] != repoB {
		t.Fatalf("expected [repoA, repoB] registered, got %v", listed)
	}
}
