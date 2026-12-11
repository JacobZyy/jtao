package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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
	if def.MaxConcurrentRuns != DefaultMaxConcurrentRuns || def.MaxConcurrentPerWorkspace != DefaultMaxConcurrentPerWorkspace {
		t.Fatalf("expected defaults 3/2, got %+v", def)
	}

	// Pre-seed unrelated top-level key to verify SaveConcurrencyConfig preserves it.
	cfgPath := filepath.Join(stateDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"customFlag":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	saved, err := SaveConcurrencyConfig(ConcurrencyConfig{
		MaxConcurrentRuns:         4,
		MaxConcurrentPerWorkspace: 1,
	})
	if err != nil {
		t.Fatalf("SaveConcurrencyConfig failed: %v", err)
	}
	if saved.MaxConcurrentRuns != 4 || saved.MaxConcurrentPerWorkspace != 1 {
		t.Fatalf("unexpected saved config: %+v", saved)
	}

	reloaded := LoadConcurrencyConfig()
	if reloaded.MaxConcurrentRuns != 4 || reloaded.MaxConcurrentPerWorkspace != 1 {
		t.Fatalf("expected reloaded 4/1, got %+v", reloaded)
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
	if unlimited.MaxConcurrentRuns != 0 || unlimited.MaxConcurrentPerWorkspace != 0 {
		t.Fatalf("expected explicit 0/0 unlimited, got %+v", unlimited)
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
	if cfg.MaxConcurrentRuns != 0 || cfg.MaxConcurrentPerWorkspace != 1 || !*cfg.MemoryGuardEnabled || *cfg.MinAvailableMemoryPct != 25 {
		t.Fatalf("expected 0/1 slots and default memory policy in old config, got %+v", cfg)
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
		WorkspaceRoot:   ws,
		WorkItemID:      "wi-queued",
		DisableWorktree: true,
		RunnerOverride:  mr,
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
