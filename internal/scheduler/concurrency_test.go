package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func stubHostMemory(t *testing.T, memory runner.HostMemory) *runner.HostMemory {
	t.Helper()
	previous := probeHostMemory
	probeHostMemory = func() runner.HostMemory { return memory }
	t.Cleanup(func() { probeHostMemory = previous })
	return &memory
}

func TestConcurrencyConfigLoadSaveAndPreservesUnknownKeys(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("JTAO_STATE_DIR", stateDir)
	stubHostMemory(t, runner.HostMemory{TotalMB: 32 * 1024})

	// Missing config falls back to defaults: global=3, perWorkspace=2.
	def := LoadConcurrencyConfig()
	if def.MaxConcurrentRuns != DefaultMaxConcurrentRuns || def.MaxConcurrentPerWorkspace != DefaultMaxConcurrentPerWorkspace || def.MaxConcurrentVerifies != 1 {
		t.Fatalf("expected defaults 3/2/1, got %+v", def)
	}

	// Pre-seed unrelated top-level key to verify SaveConcurrencyConfig preserves it.
	cfgPath := filepath.Join(stateDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"customFlag":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	saved, err := SaveConcurrencyConfig(ConcurrencyConfig{
		MaxConcurrentRuns:         4,
		MaxConcurrentPerWorkspace: 1,
		MaxConcurrentVerifies:     2,
	})
	if err != nil {
		t.Fatalf("SaveConcurrencyConfig failed: %v", err)
	}
	if saved.MaxConcurrentRuns != 4 || saved.MaxConcurrentPerWorkspace != 1 || saved.MaxConcurrentVerifies != 2 {
		t.Fatalf("unexpected saved config: %+v", saved)
	}

	reloaded := LoadConcurrencyConfig()
	if reloaded.MaxConcurrentRuns != 4 || reloaded.MaxConcurrentPerWorkspace != 1 || reloaded.MaxConcurrentVerifies != 2 {
		t.Fatalf("expected reloaded 4/1/2, got %+v", reloaded)
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"customFlag"`) {
		t.Fatalf("expected unrelated key preserved, got %s", string(raw))
	}

	// Explicit 0 means unlimited (must not revert to defaults).
	if _, err := SaveConcurrencyConfig(ConcurrencyConfig{MaxConcurrentRuns: 0, MaxConcurrentPerWorkspace: 0}); err != nil {
		t.Fatalf("SaveConcurrencyConfig 0/0 failed: %v", err)
	}
	unlimited := LoadConcurrencyConfig()
	if unlimited.MaxConcurrentRuns != 0 || unlimited.MaxConcurrentPerWorkspace != 0 || unlimited.MaxConcurrentVerifies != 0 {
		t.Fatalf("expected explicit 0/0/0 unlimited, got %+v", unlimited)
	}

	if _, err := SaveConcurrencyConfig(ConcurrencyConfig{MaxConcurrentRuns: -1, MaxConcurrentPerWorkspace: 1}); err == nil {
		t.Fatalf("expected validation error for negative maxConcurrentRuns")
	}
}

func TestConcurrencyConfigAdaptiveDefaultsAndPartialUpdates(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	memory := stubHostMemory(t, runner.HostMemory{TotalMB: 16 * 1024})
	cfg := LoadConcurrencyConfig()
	if cfg.MaxConcurrentRuns != 2 || cfg.MaxConcurrentPerWorkspace != 1 {
		t.Fatalf("expected 2/1 defaults at 16 GiB, got %+v", cfg)
	}
	if !*cfg.MemoryGuardEnabled || *cfg.MinAvailableMemoryPct != 25 {
		t.Fatalf("expected an enabled guard at 25%%, got %t at %d%%", *cfg.MemoryGuardEnabled, *cfg.MinAvailableMemoryPct)
	}

	// An explicit slot value in an older config overrides the host default for that field.
	path, err := ResolveConcurrencyConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"concurrency":{"maxConcurrentRuns":0}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg = LoadConcurrencyConfig()
	if cfg.MaxConcurrentRuns != 0 || cfg.MaxConcurrentPerWorkspace != 1 || cfg.MaxConcurrentVerifies != 1 || !*cfg.MemoryGuardEnabled || *cfg.MinAvailableMemoryPct != 25 {
		t.Fatalf("expected 0/1/1 slots and default memory policy in old config, got %+v", cfg)
	}
	if err := UpdateConcurrencyConfig(ConcurrencyConfigUpdate{
		MemoryGuardEnabled:    new(false),
		MinAvailableMemoryPct: new(0),
	}); err != nil {
		t.Fatal(err)
	}
	memory.TotalMB++
	cfg = LoadConcurrencyConfig()
	if cfg.MaxConcurrentRuns != 0 || cfg.MaxConcurrentPerWorkspace != 2 || *cfg.MemoryGuardEnabled || *cfg.MinAvailableMemoryPct != 0 {
		t.Fatalf("expected 0/2 slots and explicit false/0 memory settings, got %+v", cfg)
	}
}

func TestExecutionSlotMemoryGuard(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pressure   runner.MemoryPressureLevel
		available  int
		update     ConcurrencyConfigUpdate
		ignore     bool
		waitReason string
	}{
		{name: "available at threshold", pressure: runner.MemoryPressureNormal, available: 25},
		{name: "warning", pressure: runner.MemoryPressureWarn, available: 70, waitReason: "内存压力 warn"},
		{
			name: "critical with percentage check disabled", pressure: runner.MemoryPressureCritical, available: 70,
			update: ConcurrencyConfigUpdate{MinAvailableMemoryPct: new(0)}, waitReason: "内存压力 critical",
		},
		{
			name: "low available with unlimited slots", pressure: runner.MemoryPressureNormal, available: 24,
			update: ConcurrencyConfigUpdate{MaxConcurrentRuns: new(0), MaxConcurrentPerWorkspace: new(0)}, waitReason: "可用内存 24% 低于阈值 25%",
		},
		{
			name: "low available with percentage check disabled", pressure: runner.MemoryPressureNormal,
			update: ConcurrencyConfigUpdate{MinAvailableMemoryPct: new(0)},
		},
		{
			name: "guard disabled", pressure: runner.MemoryPressureCritical,
			update: ConcurrencyConfigUpdate{MemoryGuardEnabled: new(false)},
		},
		{name: "ignore concurrency", pressure: runner.MemoryPressureCritical, ignore: true},
		{name: "unavailable probe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("JTAO_STATE_DIR", t.TempDir())
			memory := stubHostMemory(t, runner.HostMemory{
				TotalMB:       32 * 1024,
				PressureLevel: tc.pressure,
				AvailablePct:  tc.available,
				Supported:     tc.pressure != "",
			})
			if tc.update != (ConcurrencyConfigUpdate{}) {
				if err := UpdateConcurrencyConfig(tc.update); err != nil {
					t.Fatal(err)
				}
			}
			dbPath, err := resolveGlobalSchedulerDBPath()
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			now := time.Now().UTC()
			first, err := tryAcquireExecutionSlot(ctx, dbPath, "run:first", "/repo", "wi-first", false, now)
			if err != nil || !first.acquired {
				t.Fatalf("expected first run to acquire at zero active runs, got %+v err=%v", first, err)
			}
			second, err := tryAcquireExecutionSlot(ctx, dbPath, "run:second", "/repo", "wi-second", tc.ignore, now.Add(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			if tc.waitReason == "" {
				if !second.acquired {
					t.Fatalf("expected second run to acquire, got %+v", second)
				}
				return
			}
			if second.acquired || !strings.Contains(second.waitNote, tc.waitReason) {
				t.Fatalf("expected second run to queue for %q, got %+v", tc.waitReason, second)
			}
			status := InspectConcurrencyStatus(ctx)
			if !status.MemoryGuardTriggered || status.HostMemory != *memory || status.ActiveRuns != 1 || status.QueuedRuns != 1 {
				t.Fatalf("expected triggered guard with one active and one queued run, got %+v", status)
			}
			startExecutionSlot(dbPath, "run:first").Release()
			status = InspectConcurrencyStatus(ctx)
			if status.MemoryGuardTriggered || status.ActiveRuns != 0 || status.QueuedRuns != 1 {
				t.Fatalf("expected the guard to permit the next run at zero active runs, got %+v", status)
			}
			retry, err := tryAcquireExecutionSlot(ctx, dbPath, "run:second", "/repo", "wi-second", false, now.Add(2*time.Second))
			if err != nil || !retry.acquired {
				t.Fatalf("expected queued run to acquire after the last active run released, got %+v err=%v", retry, err)
			}
		})
	}
}

func TestExecutionSlotGlobalPerWorkspaceFIFOAndWorkConserving(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	t.Setenv("JTAO_STATE_DIR", stateDir)
	stubHostMemory(t, runner.HostMemory{TotalMB: 32 * 1024, AvailablePct: 60, PressureLevel: runner.MemoryPressureNormal, Supported: true})

	if _, err := SaveConcurrencyConfig(ConcurrencyConfig{
		MaxConcurrentRuns:         3,
		MaxConcurrentPerWorkspace: 2,
	}); err != nil {
		t.Fatal(err)
	}

	dbPath, err := resolveGlobalSchedulerDBPath()
	if err != nil {
		t.Fatal(err)
	}
	wsA := filepath.Join(stateDir, "repo-a")
	wsB := filepath.Join(stateDir, "repo-b")
	base := time.Now().UTC()

	// 1. Two runs in repo-a acquire slots (wsA = 2/2, global = 2/3).
	a1, err := tryAcquireExecutionSlot(ctx, dbPath, "run:a1", wsA, "wi-a1", false, base)
	if err != nil || !a1.acquired {
		t.Fatalf("expected a1 acquired, got %+v err=%v", a1, err)
	}
	slotA1 := startExecutionSlot(dbPath, "run:a1")
	defer slotA1.Release()

	a2, err := tryAcquireExecutionSlot(ctx, dbPath, "run:a2", wsA, "wi-a2", false, base.Add(time.Second))
	if err != nil || !a2.acquired {
		t.Fatalf("expected a2 acquired, got %+v err=%v", a2, err)
	}
	slotA2 := startExecutionSlot(dbPath, "run:a2")
	defer slotA2.Release()

	// 2. Third run in repo-a must queue (wsA = 2/2 cap reached even though global is 2/3).
	a3, err := tryAcquireExecutionSlot(ctx, dbPath, "run:a3", wsA, "wi-a3", false, base.Add(2*time.Second))
	if err != nil || a3.acquired {
		t.Fatalf("expected a3 queued by per-workspace cap, got %+v err=%v", a3, err)
	}
	if !strings.Contains(a3.waitNote, "当前项目 2/2") {
		t.Fatalf("expected per-workspace wait note, got %q", a3.waitNote)
	}

	// 3. Work-conserving: run in repo-b MUST acquire the 3rd global slot without HoL blocking behind a3.
	b1, err := tryAcquireExecutionSlot(ctx, dbPath, "run:b1", wsB, "wi-b1", false, base.Add(3*time.Second))
	if err != nil || !b1.acquired {
		t.Fatalf("expected b1 acquired via work-conserving FIFO, got %+v err=%v", b1, err)
	}
	slotB1 := startExecutionSlot(dbPath, "run:b1")
	defer slotB1.Release()

	// 4. Now global is 3/3 -> second run in repo-b must queue behind global cap.
	b2, err := tryAcquireExecutionSlot(ctx, dbPath, "run:b2", wsB, "wi-b2", false, base.Add(4*time.Second))
	if err != nil || b2.acquired {
		t.Fatalf("expected b2 queued by global cap, got %+v err=%v", b2, err)
	}
	if !strings.Contains(b2.waitNote, "全局 3/3") {
		t.Fatalf("expected global wait note, got %q", b2.waitNote)
	}

	// Inspect live status reflects active=3, queued=2.
	status := InspectConcurrencyStatus(ctx)
	if status.ActiveRuns != 3 || status.QueuedRuns != 2 {
		t.Fatalf("expected active=3 queued=2, got %+v", status)
	}

	// 5. Release a1 -> global=2/3, wsA=1/2. a3 was enqueued BEFORE b2, so b2 MUST wait for a3 (FIFO fairness).
	slotA1.Release()
	b2Retry, err := tryAcquireExecutionSlot(ctx, dbPath, "run:b2", wsB, "wi-b2", false, base.Add(5*time.Second))
	if err != nil || b2Retry.acquired {
		t.Fatalf("expected b2 to yield to earlier eligible waiter a3, got %+v err=%v", b2Retry, err)
	}
	a3Retry, err := tryAcquireExecutionSlot(ctx, dbPath, "run:a3", wsA, "wi-a3", false, base.Add(6*time.Second))
	if err != nil || !a3Retry.acquired {
		t.Fatalf("expected earlier waiter a3 to acquire freed slot, got %+v err=%v", a3Retry, err)
	}
	slotA3 := startExecutionSlot(dbPath, "run:a3")
	defer slotA3.Release()

	// 6. Hot-updating global limit to 4 immediately allows b2 to acquire on next check.
	if _, err := SaveConcurrencyConfig(ConcurrencyConfig{
		MaxConcurrentRuns:         4,
		MaxConcurrentPerWorkspace: 2,
	}); err != nil {
		t.Fatal(err)
	}
	b2AfterRaise, err := tryAcquireExecutionSlot(ctx, dbPath, "run:b2", wsB, "wi-b2", false, base.Add(7*time.Second))
	if err != nil || !b2AfterRaise.acquired {
		t.Fatalf("expected b2 acquired after raising global limit to 4, got %+v err=%v", b2AfterRaise, err)
	}
	slotB2 := startExecutionSlot(dbPath, "run:b2")
	defer slotB2.Release()

	// 7. ignoreConcurrency bypasses caps and still occupies a slot.
	urgent, err := tryAcquireExecutionSlot(ctx, dbPath, "run:urgent", wsA, "wi-urgent", true, base.Add(8*time.Second))
	if err != nil || !urgent.acquired {
		t.Fatalf("expected urgent run to bypass concurrency limit, got %+v err=%v", urgent, err)
	}
	slotUrgent := startExecutionSlot(dbPath, "run:urgent")
	defer slotUrgent.Release()

	afterUrgent := InspectConcurrencyStatus(ctx)
	if afterUrgent.ActiveRuns != 5 {
		t.Fatalf("expected 5 active slots including urgent bypass, got %+v", afterUrgent)
	}
}

func TestExecutionSlotReclaimsExpiredAndDeadOwners(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	t.Setenv("JTAO_STATE_DIR", stateDir)

	if _, err := SaveConcurrencyConfig(ConcurrencyConfig{
		MaxConcurrentRuns:         1,
		MaxConcurrentPerWorkspace: 1,
	}); err != nil {
		t.Fatal(err)
	}

	dbPath, err := resolveGlobalSchedulerDBPath()
	if err != nil {
		t.Fatal(err)
	}
	db, err := openGlobalSchedulerDB(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	now := time.Now().UTC()
	// Insert a non-expired slot owned by a dead/recycled identity on current host.
	_, err = db.ExecContext(ctx, `
		INSERT INTO execution_slots (run_id, workspace_key, work_item_id, owner_pid, owner_identity, hostname, acquired_at, heartbeat_at, expires_at)
		VALUES ('run:stale', '/repo', 'wi-stale', ?, '0:0', ?, ?, ?, ?)
	`, os.Getpid(), host, now.Add(-time.Minute).Format(time.RFC3339Nano), now.Add(-time.Minute).Format(time.RFC3339Nano), now.Add(time.Minute).Format(time.RFC3339Nano))
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}

	attempt, err := tryAcquireExecutionSlot(ctx, dbPath, "run:fresh", "/repo", "wi-fresh", false, now)
	if err != nil || !attempt.acquired {
		t.Fatalf("expected stale slot with mismatched identity to be reclaimed, got %+v err=%v", attempt, err)
	}
	startExecutionSlot(dbPath, "run:fresh").Release()
}

func TestSoloRunQueuesUntilExecutionSlotReleased(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	ws := t.TempDir()
	t.Setenv("JTAO_STATE_DIR", stateDir)

	if _, err := SaveConcurrencyConfig(ConcurrencyConfig{
		MaxConcurrentRuns:         1,
		MaxConcurrentPerWorkspace: 1,
	}); err != nil {
		t.Fatal(err)
	}

	// Pre-occupy the single global slot.
	dbPath, err := resolveGlobalSchedulerDBPath()
	if err != nil {
		t.Fatal(err)
	}
	heldAttempt, err := tryAcquireExecutionSlot(ctx, dbPath, "run:holder", ws, "wi-holder", false, time.Now().UTC())
	if err != nil || !heldAttempt.acquired {
		t.Fatalf("expected holder slot acquired, got %+v err=%v", heldAttempt, err)
	}
	holderSlot := startExecutionSlot(dbPath, "run:holder")
	defer holderSlot.Release()

	wf := workflow.NewService()
	defer wf.Close()
	if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
		WorkspaceRoot: ws,
		ID:            "wi-queued",
		Title:         "Queued Solo item",
		Objective:     "Wait for slot then complete",
	}); err != nil {
		t.Fatal(err)
	}

	var observedWaiting atomic.Bool
	var sleepCalls atomic.Int32
	svc := &SoloService{
		Workflow: wf,
		SleepFunc: func(c context.Context, _ time.Duration) error {
			n := sleepCalls.Add(1)
			if n == 1 {
				snap, _ := InspectRun(c, wf, ws, "", "wi-queued")
				if snap != nil && snap.Run.Status == "waiting" && strings.Contains(snap.Run.SummaryText, "排队等待执行槽位") {
					observedWaiting.Store(true)
				}
				holderSlot.Release()
			}
			return nil
		},
	}

	mr := &mockRunner{
		turns: []func(ctx context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error){
			func(_ context.Context, _ runner.RunTurnInput) (runner.RunTurnResult, error) {
				if !observedWaiting.Load() {
					t.Errorf("agent ran before slot was released / waiting state observed")
				}
				return runner.RunTurnResult{
					ExitCode: 0,
					ParsedJSON: map[string]any{
						"outcome":      "success",
						"summary":      "done after slot",
						"evidenceRefs": []any{"file:ok.txt"},
						"selfReport":   map[string]any{"progressMade": true},
					},
				}, nil
			},
		},
	}

	res, err := svc.Run(ctx, SoloRunInput{
		WorkspaceRoot:  ws,
		WorkItemID:     "wi-queued",
		IsolationMode:  workflow.IsolationDirect,
		RunnerOverride: mr,
	})
	if err != nil {
		t.Fatalf("SoloService.Run failed: %v", err)
	}
	if !observedWaiting.Load() {
		t.Fatalf("expected run to enter waiting state with queue summary before slot release")
	}
	if res.Run.Status != "done" {
		t.Fatalf("expected run to complete after acquiring freed slot, got status=%s note=%s", res.Run.Status, res.FinalNote)
	}
	if st := InspectConcurrencyStatus(ctx); st.ActiveRuns != 0 || st.QueuedRuns != 0 {
		t.Fatalf("expected all slots and queue entries released after completion, got %+v", st)
	}
}

func TestVerifySlotsGrantOnlyOneConcurrentAcquire(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	queued := errors.New("verify queued")
	type result struct {
		slot *ExecutionSlot
		err  error
	}
	start := make(chan struct{})
	finished := make(chan result, 2)
	for _, id := range []string{"run:a", "run:b"} {
		go func() {
			<-start
			slot, err := AcquireVerifySlot(ctx, id, false, func(string) error { return queued })
			finished <- result{slot, err}
		}()
	}
	close(start)
	granted, waiting := 0, 0
	for range 2 {
		r := <-finished
		switch {
		case r.err == nil && r.slot != nil:
			granted++
			defer r.slot.Release()
		case r.slot == nil && errors.Is(r.err, queued):
			waiting++
		default:
			r.slot.Release()
			t.Errorf("unexpected verification acquire result: %v", r.err)
		}
	}
	if granted != 1 || waiting != 1 {
		t.Fatalf("expected one concurrent acquire and one waiter, got %d and %d", granted, waiting)
	}
}

func TestVerifySlotsUseFIFOAndTrackBypass(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	holder, err := AcquireVerifySlot(ctx, "run:holder", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	dbPath, err := resolveGlobalSchedulerDBPath()
	if err != nil {
		t.Fatal(err)
	}
	db, err := openGlobalSchedulerDB(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	try := func(id string, waitNote string) {
		t.Helper()
		attempt, err := tryAcquireVerifySlot(ctx, db, id, "run:"+id, 1)
		if err != nil || attempt.acquired != (waitNote == "") || !strings.Contains(attempt.waitNote, waitNote) {
			t.Fatalf("acquire %s with expected wait note %q: got %+v, %v", id, waitNote, attempt, err)
		}
	}
	try("first", "排第 1 位")
	try("second", "排第 2 位")
	try("first", "排第 1 位")
	if status := InspectConcurrencyStatus(ctx); status.ActiveVerifies != 1 || status.QueuedVerifies != 2 || status.ActiveRuns != 0 {
		t.Fatalf("expected independent verify occupancy 1 active and 2 queued, got %+v", status)
	}

	bypass, err := AcquireVerifySlot(ctx, "run:urgent", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bypass.Release()
	if status := InspectConcurrencyStatus(ctx); status.ActiveVerifies != 2 || status.QueuedVerifies != 2 {
		t.Fatalf("expected tracked bypass without consuming the queue, got %+v", status)
	}
	bypass.Release()
	holder.Release()

	try("second", "排第 2 位")
	try("first", "")
	first := startGlobalSlot(dbPath, "first", verifySlots, verifyQueue)
	defer first.Release()
	try("second", "排第 1 位")
	first.Release()
	try("second", "")
	startGlobalSlot(dbPath, "second", verifySlots, verifyQueue).Release()
	if status := InspectConcurrencyStatus(ctx); status.ActiveVerifies != 0 || status.QueuedVerifies != 0 {
		t.Fatalf("expected empty verify slots and queue, got %+v", status)
	}
}

func TestVerifySlotCancellationAndUnlimited(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	holder, err := AcquireVerifySlot(ctx, "run:verify", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()

	waitCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()
	slot, err := AcquireVerifySlot(waitCtx, "run:verify", false, func(note string) error {
		if !strings.Contains(note, "排队等待验收槽位") {
			t.Fatalf("expected verify wait note, got %q", note)
		}
		if status := InspectConcurrencyStatus(ctx); status.ActiveVerifies != 1 || status.QueuedVerifies != 1 {
			t.Fatalf("expected a separate queued request for the same run, got %+v", status)
		}
		cancelWait()
		return nil
	})
	if slot != nil || !errors.Is(err, context.Canceled) {
		slot.Release()
		t.Fatalf("expected cancellation while queued, got slot=%v err=%v", slot, err)
	}
	if status := InspectConcurrencyStatus(ctx); status.ActiveVerifies != 1 || status.QueuedVerifies != 0 {
		t.Fatalf("expected cancellation to remove only its own queue entry, got %+v", status)
	}

	if err := UpdateConcurrencyConfig(ConcurrencyConfigUpdate{MaxConcurrentVerifies: new(0)}); err != nil {
		t.Fatal(err)
	}
	unlimited, err := AcquireVerifySlot(ctx, "run:verify", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unlimited.Release()
	if status := InspectConcurrencyStatus(ctx); status.MaxConcurrentVerifies != 0 || status.ActiveVerifies != 2 || status.QueuedVerifies != 0 {
		t.Fatalf("expected unlimited mode to admit and count both verifies, got %+v", status)
	}
}

func TestVerifySlotReclaimsStaleOwnersAndRefreshesLease(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dbPath, err := resolveGlobalSchedulerDBPath()
	if err != nil {
		t.Fatal(err)
	}
	db, err := openGlobalSchedulerDB(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	nowISO := now.Format(time.RFC3339Nano)
	host, _ := os.Hostname()
	// A recycled PID can still have a future expiry, and a live queue owner can have an expired lease.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO verify_slots (verify_id, run_id, owner_pid, owner_identity, hostname, acquired_at, heartbeat_at, expires_at)
		VALUES ('stale', 'run:old', ?, '0:0', ?, ?, ?, ?)
	`, os.Getpid(), host, nowISO, nowISO, now.Add(time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO verify_queue (verify_id, run_id, owner_pid, hostname, heartbeat_at, expires_at)
		VALUES ('expired', 'run:old', ?, ?, ?, ?)
	`, os.Getpid(), host, nowISO, now.Add(-time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if status := InspectConcurrencyStatus(ctx); status.ActiveVerifies != 0 || status.QueuedVerifies != 0 {
		t.Fatalf("expected stale owners excluded from status, got %+v", status)
	}
	slot, err := AcquireVerifySlot(ctx, "run:replacement", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.Release()
	var stale int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM verify_slots WHERE verify_id = 'stale') + (SELECT COUNT(*) FROM verify_queue)`).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("expected stale rows to be removed, got %d rows, err=%v", stale, err)
	}
	shortExpiry := now.Add(time.Second)
	if _, err := db.ExecContext(ctx, `UPDATE verify_slots SET expires_at = ? WHERE verify_id = ?`, shortExpiry.Format(time.RFC3339Nano), slot.id); err != nil {
		t.Fatal(err)
	}
	slot.touchHeartbeat()
	var expiry string
	if err := db.QueryRowContext(ctx, `SELECT expires_at FROM verify_slots WHERE verify_id = ?`, slot.id).Scan(&expiry); err != nil {
		t.Fatal(err)
	}
	if renewed, err := time.Parse(time.RFC3339Nano, expiry); err != nil || !renewed.After(shortExpiry) {
		t.Fatalf("expected the verify slot's expiry to be renewed, got %q, err=%v", expiry, err)
	}
}

func TestSoloHostVerificationSerializesAcrossWorkspaces(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("JTAO_STATE_DIR", "")
	t.Setenv("JTAO_CONFIG_PATH", filepath.Join(stateDir, "config.json"))
	t.Setenv("JTAO_SCHEDULER_DB", filepath.Join(stateDir, "scheduler.db"))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	wf := workflow.NewService()
	defer wf.Close()
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	if err := UpdateConcurrencyConfig(ConcurrencyConfigUpdate{MaxConcurrentRuns: new(2), MemoryGuardEnabled: new(false)}); err != nil {
		t.Fatal(err)
	}

	shared := t.TempDir()
	guard := filepath.Join(shared, "verify-running")
	proceed := filepath.Join(shared, "verify-proceed")
	svc := &SoloService{Workflow: wf}
	startSolo := func(ws, ready string) <-chan SoloRunResult {
		t.Helper()
		if _, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
			WorkspaceRoot: ws,
			ID:            "verify-item",
			Title:         "Verify from the host",
			Nodes: []workflow.TaskNode{{
				ID: "check", Title: "Host check", NodeKind: workflow.NodeKindVerify,
				VerifySpec: &workflow.VerifyCommandSpec{
					Command: "sh",
					Args: []string{"-ec", `
						mkdir "$1"
						trap 'rmdir "$1"' EXIT
						touch "$2"
						while [ ! -f "$3" ]; do sleep 0.02; done
					`, "sh", guard, ready, proceed},
				},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		done := make(chan SoloRunResult, 1)
		workers.Go(func() {
			result, err := svc.Run(ctx, SoloRunInput{
				WorkspaceRoot: ws, WorkItemID: "verify-item", IsolationMode: workflow.IsolationDirect,
				RunnerOverride: stubAgentRunner{fn: func(context.Context, runner.RunTurnInput) (runner.RunTurnResult, error) {
					t.Error("expected the host VerifySpec to pass without an agent turn")
					return runner.RunTurnResult{}, errors.New("unexpected agent turn")
				}},
			})
			if err != nil {
				t.Errorf("run %s: %v", ws, err)
			}
			done <- result
		})
		return done
	}
	waitUntil := func(description string, check func() bool) {
		t.Helper()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for !check() {
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s: %v", description, ctx.Err())
			case <-ticker.C:
			}
		}
	}

	firstReady := filepath.Join(shared, "first-ready")
	firstDone := startSolo(t.TempDir(), firstReady)
	waitUntil("first VerifySpec to start", func() bool {
		_, err := os.Stat(firstReady)
		return err == nil
	})
	secondWorkspace := t.TempDir()
	secondReady := filepath.Join(shared, "second-ready")
	secondDone := startSolo(secondWorkspace, secondReady)
	waitUntil("second Solo to report verification queueing", func() bool {
		run, err := svc.Status(ctx, secondWorkspace, "", "verify-item")
		return err == nil && run != nil && run.Status == "waiting" && strings.Contains(run.SummaryText, "排队等待验收槽位")
	})
	if status := InspectConcurrencyStatus(ctx); status.MaxConcurrentVerifies != 1 || status.ActiveVerifies != 1 || status.QueuedVerifies != 1 || status.ActiveRuns != 2 {
		t.Fatalf("expected both Solo runs admitted but only one verify active, got %+v", status)
	}
	if _, err := os.Stat(secondReady); !os.IsNotExist(err) {
		t.Fatalf("second VerifySpec started before the first finished: %v", err)
	}
	if err := os.WriteFile(proceed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, done := range []<-chan SoloRunResult{firstDone, secondDone} {
		select {
		case result := <-done:
			if result.Run.Status != "done" || result.Turns != 0 {
				t.Fatalf("expected host verification to complete the Solo run, got %+v", result)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if status := InspectConcurrencyStatus(ctx); status.ActiveVerifies != 0 || status.QueuedVerifies != 0 {
		t.Fatalf("expected all verify slots and queue entries released, got %+v", status)
	}
}
