package scheduler

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func TestAcquireLeaseTakesOverRecycledPIDIdentity(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("process creation identity check requires darwin or linux")
	}

	ctx := context.Background()
	ws := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()

	db, err := wf.DB(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	now := time.Now().UTC()

	// Seed a non-expired lease whose PID belongs to this live process, but whose
	// owner_identity is from an earlier process (simulating OS PID reuse).
	if _, err := db.ExecContext(ctx, `
		INSERT INTO run_leases (lease_key, run_id, owner_pid, owner_identity, hostname, acquired_at, heartbeat_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, "workitem:wi-reuse", "run:old", os.Getpid(), "1:000000", host,
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Add(2*time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	before, err := loadLeaseByKey(ctx, db, "workitem:wi-reuse")
	if err != nil {
		t.Fatal(err)
	}
	if before == nil || before.Alive {
		t.Fatalf("expected recycled-PID lease to report Alive=false, got %+v", before)
	}

	lease, err := AcquireLease(ctx, db, "workitem:wi-reuse", "run:new")
	if err != nil {
		t.Fatalf("expected AcquireLease to take over recycled-PID lease, got %v", err)
	}
	defer lease.Release()

	after, err := loadLeaseByKey(ctx, db, "workitem:wi-reuse")
	if err != nil {
		t.Fatal(err)
	}
	if after == nil || after.RunID != "run:new" || !after.Alive || after.OwnerIdentity == "" || after.OwnerIdentity == "1:000000" {
		t.Fatalf("expected live lease with real owner identity, got %+v", after)
	}

	// While run:new holds a matching live identity, another run must be rejected.
	if _, err := AcquireLease(ctx, db, "workitem:wi-reuse", "run:contender"); err == nil {
		t.Fatalf("expected contention error while live owner holds matching identity")
	}
}

func TestAcquireLeaseTakesOverZombieOwner(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("zombie inspection requires darwin or linux")
	}

	ctx := context.Background()
	ws := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()

	db, err := wf.DB(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()

	// Wait until the unreaped child reaches zombie state (ProcessIdentity reports alive=false).
	deadline := time.Now().Add(2 * time.Second)
	for runner.IsProcessOwnerAlive(cmd.Process.Pid, "") {
		if time.Now().After(deadline) {
			t.Fatalf("child pid %d did not transition to zombie in time", cmd.Process.Pid)
		}
		time.Sleep(5 * time.Millisecond)
	}

	host, _ := os.Hostname()
	now := time.Now().UTC()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO run_leases (lease_key, run_id, owner_pid, owner_identity, hostname, acquired_at, heartbeat_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, "workitem:wi-zombie", "run:zombie", cmd.Process.Pid, "", host,
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Add(2*time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	lease, err := AcquireLease(ctx, db, "workitem:wi-zombie", "run:fresh")
	if err != nil {
		t.Fatalf("expected AcquireLease to take over zombie lease, got %v", err)
	}
	defer lease.Release()
}

func TestRequestStopRefusesToSignalRecycledPID(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("process creation identity check requires darwin or linux")
	}

	ctx := context.Background()
	ws := t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()

	wi, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		Title:         "Recycled PID stop test",
		Objective:     "Verify RequestStop does not signal a recycled PID",
		Blueprint:     "single",
	})
	if err != nil {
		t.Fatal(err)
	}

	db, err := wf.DB(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	runID := "run:solo:recycled"
	if err := insertRun(ctx, db, RunRecord{
		ID:            runID,
		WorkItemID:    wi.ID,
		Mode:          "solo",
		Provider:      "codex",
		Status:        "running",
		MaxIterations: 3,
		CreatedAt:     now.Format(time.RFC3339Nano),
		UpdatedAt:     now.Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatal(err)
	}

	host, _ := os.Hostname()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO run_leases (lease_key, run_id, owner_pid, owner_identity, hostname, acquired_at, heartbeat_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, "workitem:"+wi.ID, runID, os.Getpid(), "1:000000", host,
		now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Add(2*time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	res, err := RequestStop(ctx, wf, ws, runID, "", "operator-stop", true)
	if err != nil {
		t.Fatalf("RequestStop failed: %v", err)
	}
	if res.SignaledPID != 0 {
		t.Fatalf("expected RequestStop not to signal mismatched/recycled PID, got signaledPid=%d", res.SignaledPID)
	}
}
