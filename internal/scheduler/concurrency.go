package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/JacobZyy/jtao/internal/runner"
)

const (
	// DefaultMaxConcurrentRuns bounds total simultaneously executing runs across all repositories.
	DefaultMaxConcurrentRuns = 3
	// DefaultMaxConcurrentPerWorkspace bounds simultaneously executing runs within the same repository.
	DefaultMaxConcurrentPerWorkspace = 2

	defaultSlotPollInterval = 2 * time.Second
)

// ConcurrencyConfig defines global and per-workspace execution concurrency limits.
// A limit of 0 disables enforcement for that dimension (unlimited).
type ConcurrencyConfig struct {
	MaxConcurrentRuns         int `json:"maxConcurrentRuns"`
	MaxConcurrentPerWorkspace int `json:"maxConcurrentPerWorkspace"`
}

// ConcurrencyStatus reports the active concurrency limits and live global slot/queue counts.
type ConcurrencyStatus struct {
	MaxConcurrentRuns         int            `json:"maxConcurrentRuns"`
	MaxConcurrentPerWorkspace int            `json:"maxConcurrentPerWorkspace"`
	ActiveRuns                int            `json:"activeRuns"`
	QueuedRuns                int            `json:"queuedRuns"`
	ActiveByWorkspace         map[string]int `json:"activeByWorkspace,omitempty"`
	ConfigPath                string         `json:"configPath,omitempty"`
}

// ExecutionSlot represents a live execution slot held by a Solo or Team run in ~/.jtao/scheduler.db.
type ExecutionSlot struct {
	dbPath string
	runID  string
	stopCh chan struct{}
}

type rawConcurrencyConfig struct {
	MaxConcurrentRuns         *int `json:"maxConcurrentRuns,omitempty"`
	MaxConcurrentPerWorkspace *int `json:"maxConcurrentPerWorkspace,omitempty"`
}

const globalSchedulerSchemaSQL = `
CREATE TABLE IF NOT EXISTS execution_slots (
  run_id         TEXT PRIMARY KEY,
  workspace_key  TEXT NOT NULL,
  work_item_id   TEXT NOT NULL,
  owner_pid      INTEGER NOT NULL,
  owner_identity TEXT NOT NULL DEFAULT '',
  hostname       TEXT NOT NULL,
  acquired_at    TEXT NOT NULL,
  heartbeat_at   TEXT NOT NULL,
  expires_at     TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS execution_queue (
  run_id         TEXT PRIMARY KEY,
  workspace_key  TEXT NOT NULL,
  work_item_id   TEXT NOT NULL,
  enqueued_at    TEXT NOT NULL,
  owner_pid      INTEGER NOT NULL,
  owner_identity TEXT NOT NULL DEFAULT '',
  hostname       TEXT NOT NULL,
  heartbeat_at   TEXT NOT NULL,
  expires_at     TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_execution_slots_ws ON execution_slots(workspace_key);
CREATE INDEX IF NOT EXISTS idx_execution_queue_order ON execution_queue(enqueued_at, run_id);
`

// DefaultConcurrencyConfig returns the default global (3) and per-workspace (2) limits.
func DefaultConcurrencyConfig() ConcurrencyConfig {
	return ConcurrencyConfig{
		MaxConcurrentRuns:         DefaultMaxConcurrentRuns,
		MaxConcurrentPerWorkspace: DefaultMaxConcurrentPerWorkspace,
	}
}

func concurrencyControlDisabledInTest() bool {
	if !testing.Testing() {
		return false
	}
	return strings.TrimSpace(os.Getenv("JTAO_STATE_DIR")) == "" &&
		strings.TrimSpace(os.Getenv("JTAO_CONFIG_PATH")) == "" &&
		strings.TrimSpace(os.Getenv("JTAO_SCHEDULER_DB")) == ""
}

// ResolveConcurrencyConfigPath returns the global config path (~/.jtao/config.json),
// honoring JTAO_CONFIG_PATH or JTAO_STATE_DIR when set.
func ResolveConcurrencyConfigPath() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv("JTAO_CONFIG_PATH")); explicit != "" {
		return filepath.Abs(explicit)
	}
	if stateDir := strings.TrimSpace(os.Getenv("JTAO_STATE_DIR")); stateDir != "" {
		abs, err := filepath.Abs(stateDir)
		if err != nil {
			return "", fmt.Errorf("resolve JTAO_STATE_DIR: %w", err)
		}
		return filepath.Join(abs, "config.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("resolve home directory for config: %w", err)
	}
	return filepath.Join(home, ".jtao", "config.json"), nil
}

func resolveGlobalSchedulerDBPath() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv("JTAO_SCHEDULER_DB")); explicit != "" {
		return filepath.Abs(explicit)
	}
	if stateDir := strings.TrimSpace(os.Getenv("JTAO_STATE_DIR")); stateDir != "" {
		abs, err := filepath.Abs(stateDir)
		if err != nil {
			return "", fmt.Errorf("resolve JTAO_STATE_DIR: %w", err)
		}
		return filepath.Join(abs, "scheduler.db"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("resolve home directory for scheduler db: %w", err)
	}
	return filepath.Join(home, ".jtao", "scheduler.db"), nil
}

// LoadConcurrencyConfig reads concurrency limits from ~/.jtao/config.json,
// falling back to DefaultConcurrencyConfig when missing or partially configured.
func LoadConcurrencyConfig() ConcurrencyConfig {
	cfg := DefaultConcurrencyConfig()
	if concurrencyControlDisabledInTest() {
		return cfg
	}
	cfgPath, err := ResolveConcurrencyConfigPath()
	if err != nil {
		return cfg
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil || len(raw) == 0 {
		return cfg
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return cfg
	}
	concRaw, ok := root["concurrency"]
	if !ok || len(concRaw) == 0 {
		return cfg
	}
	var parsed rawConcurrencyConfig
	if err := json.Unmarshal(concRaw, &parsed); err != nil {
		return cfg
	}
	if parsed.MaxConcurrentRuns != nil && *parsed.MaxConcurrentRuns >= 0 {
		cfg.MaxConcurrentRuns = *parsed.MaxConcurrentRuns
	}
	if parsed.MaxConcurrentPerWorkspace != nil && *parsed.MaxConcurrentPerWorkspace >= 0 {
		cfg.MaxConcurrentPerWorkspace = *parsed.MaxConcurrentPerWorkspace
	}
	return cfg
}

// SaveConcurrencyConfig validates and atomically persists concurrency limits to ~/.jtao/config.json,
// preserving any unrelated top-level keys already present in the file.
func SaveConcurrencyConfig(cfg ConcurrencyConfig) (ConcurrencyConfig, error) {
	if cfg.MaxConcurrentRuns < 0 {
		return ConcurrencyConfig{}, fmt.Errorf("maxConcurrentRuns must be >= 0 (0 = unlimited)")
	}
	if cfg.MaxConcurrentPerWorkspace < 0 {
		return ConcurrencyConfig{}, fmt.Errorf("maxConcurrentPerWorkspace must be >= 0 (0 = unlimited)")
	}
	cfgPath, err := ResolveConcurrencyConfigPath()
	if err != nil {
		return ConcurrencyConfig{}, err
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return ConcurrencyConfig{}, fmt.Errorf("create config directory: %w", err)
	}

	root := make(map[string]json.RawMessage)
	if existing, err := os.ReadFile(cfgPath); err == nil && len(existing) > 0 {
		_ = json.Unmarshal(existing, &root)
	}
	encodedConc, err := json.Marshal(cfg)
	if err != nil {
		return ConcurrencyConfig{}, err
	}
	root["concurrency"] = encodedConc

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return ConcurrencyConfig{}, err
	}
	out = append(out, '\n')

	tmpPath := fmt.Sprintf("%s.tmp.%d.%d", cfgPath, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmpPath, out, 0o600); err != nil {
		return ConcurrencyConfig{}, fmt.Errorf("write temp config: %w", err)
	}
	if err := os.Rename(tmpPath, cfgPath); err != nil {
		_ = os.Remove(tmpPath)
		return ConcurrencyConfig{}, fmt.Errorf("commit config: %w", err)
	}
	return cfg, nil
}

// InspectConcurrencyStatus returns active limits plus live slot and queue occupancy
// without creating ~/.jtao/scheduler.db when it does not exist yet.
func InspectConcurrencyStatus(ctx context.Context) ConcurrencyStatus {
	cfg := LoadConcurrencyConfig()
	status := ConcurrencyStatus{
		MaxConcurrentRuns:         cfg.MaxConcurrentRuns,
		MaxConcurrentPerWorkspace: cfg.MaxConcurrentPerWorkspace,
	}
	if concurrencyControlDisabledInTest() {
		return status
	}
	if cfgPath, err := ResolveConcurrencyConfigPath(); err == nil {
		status.ConfigPath = cfgPath
	}
	dbPath, err := resolveGlobalSchedulerDBPath()
	if err != nil {
		return status
	}
	if _, statErr := os.Stat(dbPath); statErr != nil {
		return status
	}

	db, err := openGlobalSchedulerDB(ctx, dbPath)
	if err != nil {
		return status
	}
	defer func() { _ = db.Close() }()

	now := time.Now().UTC()
	host, _ := os.Hostname()
	activeByWS := make(map[string]int)

	if slots, err := loadSlotOwners(ctx, db, "execution_slots"); err == nil {
		for _, row := range slots {
			if isSlotOwnerAlive(row, now, host) {
				status.ActiveRuns++
				activeByWS[row.workspaceKey]++
			}
		}
	}
	if queued, err := loadSlotOwners(ctx, db, "execution_queue"); err == nil {
		for _, row := range queued {
			if isSlotOwnerAlive(row, now, host) {
				status.QueuedRuns++
			}
		}
	}
	if len(activeByWS) > 0 {
		status.ActiveByWorkspace = activeByWS
	}
	return status
}

func resolveWorkspaceConcurrencyKey(workspaceRoot string) string {
	trimmed := strings.TrimSpace(workspaceRoot)
	if trimmed == "" {
		return ""
	}
	if primary, err := runner.ResolvePrimaryWorktree(trimmed); err == nil && strings.TrimSpace(primary) != "" {
		if abs, aErr := filepath.Abs(primary); aErr == nil {
			return abs
		}
		return filepath.Clean(primary)
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		return abs
	}
	return filepath.Clean(trimmed)
}

func openGlobalSchedulerDB(ctx context.Context, dbPath string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("create global scheduler directory: %w", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open global scheduler sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA synchronous = NORMAL;",
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("apply global scheduler pragma %q: %w", stmt, err)
		}
	}
	if _, err := db.ExecContext(ctx, globalSchedulerSchemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init global scheduler schema: %w", err)
	}
	return db, nil
}

type slotOwnerRow struct {
	runID         string
	workspaceKey  string
	workItemID    string
	enqueuedAt    string
	ownerPID      int
	ownerIdentity string
	hostname      string
	expiresAt     string
}

func isSlotOwnerAlive(row slotOwnerRow, now time.Time, localHost string) bool {
	expTime, err := time.Parse(time.RFC3339Nano, row.expiresAt)
	if err != nil || !expTime.After(now) {
		return false
	}
	if row.hostname != localHost {
		return true
	}
	return runner.IsProcessOwnerAlive(row.ownerPID, row.ownerIdentity)
}

func loadSlotOwners(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, table string) ([]slotOwnerRow, error) {
	var query string
	if table == "execution_queue" {
		query = `SELECT run_id, workspace_key, work_item_id, enqueued_at, owner_pid, owner_identity, hostname, expires_at FROM execution_queue ORDER BY enqueued_at ASC, run_id ASC`
	} else {
		query = `SELECT run_id, workspace_key, work_item_id, acquired_at, owner_pid, owner_identity, hostname, expires_at FROM execution_slots`
	}
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []slotOwnerRow
	for rows.Next() {
		var r slotOwnerRow
		if err := rows.Scan(&r.runID, &r.workspaceKey, &r.workItemID, &r.enqueuedAt, &r.ownerPID, &r.ownerIdentity, &r.hostname, &r.expiresAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func withImmediateTx(ctx context.Context, db *sql.DB, fn func(conn *sql.Conn) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

type slotAcquireAttempt struct {
	acquired bool
	waitNote string
}

func tryAcquireExecutionSlot(
	ctx context.Context,
	dbPath string,
	runID string,
	workspaceKey string,
	workItemID string,
	ignoreConcurrency bool,
	now time.Time,
) (slotAcquireAttempt, error) {
	db, err := openGlobalSchedulerDB(ctx, dbPath)
	if err != nil {
		return slotAcquireAttempt{}, err
	}
	defer func() { _ = db.Close() }()

	cfg := LoadConcurrencyConfig()
	host, _ := os.Hostname()
	pid := os.Getpid()
	ownerIdentity, _, _ := runner.ProcessIdentity(pid)
	nowISO := now.UTC().Format(time.RFC3339Nano)
	expiresISO := now.UTC().Add(defaultLeaseTTL).Format(time.RFC3339Nano)

	var attempt slotAcquireAttempt
	err = withImmediateTx(ctx, db, func(conn *sql.Conn) error {
		// 1. Prune expired or dead process owners from slots and queue.
		rawSlots, err := loadSlotOwners(ctx, conn, "execution_slots")
		if err != nil {
			return err
		}
		activeByWS := make(map[string]int)
		globalActive := 0
		alreadyHeld := false
		for _, row := range rawSlots {
			if !isSlotOwnerAlive(row, now.UTC(), host) {
				if _, err := conn.ExecContext(ctx, `DELETE FROM execution_slots WHERE run_id = ?`, row.runID); err != nil {
					return err
				}
				continue
			}
			if row.runID == runID {
				alreadyHeld = true
			}
			globalActive++
			activeByWS[row.workspaceKey]++
		}

		if alreadyHeld {
			if _, err := conn.ExecContext(ctx, `
				UPDATE execution_slots
				SET owner_pid = ?, owner_identity = ?, hostname = ?, heartbeat_at = ?, expires_at = ?
				WHERE run_id = ?
			`, pid, ownerIdentity, host, nowISO, expiresISO, runID); err != nil {
				return err
			}
			_, _ = conn.ExecContext(ctx, `DELETE FROM execution_queue WHERE run_id = ?`, runID)
			attempt.acquired = true
			return nil
		}

		rawQueue, err := loadSlotOwners(ctx, conn, "execution_queue")
		if err != nil {
			return err
		}
		liveQueue := make([]slotOwnerRow, 0, len(rawQueue)+1)
		selfQueued := false
		for _, row := range rawQueue {
			if !isSlotOwnerAlive(row, now.UTC(), host) {
				if _, err := conn.ExecContext(ctx, `DELETE FROM execution_queue WHERE run_id = ?`, row.runID); err != nil {
					return err
				}
				continue
			}
			if row.runID == runID {
				selfQueued = true
				row.ownerPID = pid
				row.ownerIdentity = ownerIdentity
				row.hostname = host
				row.expiresAt = expiresISO
			}
			liveQueue = append(liveQueue, row)
		}

		// 2. Bypass check for explicit ignoreConcurrency or unlimited config.
		if ignoreConcurrency || (cfg.MaxConcurrentRuns == 0 && cfg.MaxConcurrentPerWorkspace == 0) {
			if _, err := conn.ExecContext(ctx, `DELETE FROM execution_queue WHERE run_id = ?`, runID); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO execution_slots (run_id, workspace_key, work_item_id, owner_pid, owner_identity, hostname, acquired_at, heartbeat_at, expires_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, runID, workspaceKey, workItemID, pid, ownerIdentity, host, nowISO, nowISO, expiresISO); err != nil {
				return err
			}
			attempt.acquired = true
			return nil
		}

		// 3. Upsert self into FIFO queue while preserving initial enqueued_at.
		if selfQueued {
			if _, err := conn.ExecContext(ctx, `
				UPDATE execution_queue
				SET workspace_key = ?, work_item_id = ?, owner_pid = ?, owner_identity = ?, hostname = ?, heartbeat_at = ?, expires_at = ?
				WHERE run_id = ?
			`, workspaceKey, workItemID, pid, ownerIdentity, host, nowISO, expiresISO, runID); err != nil {
				return err
			}
		} else {
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO execution_queue (run_id, workspace_key, work_item_id, enqueued_at, owner_pid, owner_identity, hostname, heartbeat_at, expires_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, runID, workspaceKey, workItemID, nowISO, pid, ownerIdentity, host, nowISO, expiresISO); err != nil {
				return err
			}
			liveQueue = append(liveQueue, slotOwnerRow{
				runID:         runID,
				workspaceKey:  workspaceKey,
				workItemID:    workItemID,
				enqueuedAt:    nowISO,
				ownerPID:      pid,
				ownerIdentity: ownerIdentity,
				hostname:      host,
				expiresAt:     expiresISO,
			})
		}

		// 4. Fair work-conserving FIFO simulation: earlier eligible waiters reserve
		//    free slots first, while blocked workspaces do not stall other workspaces.
		simGlobal := globalActive
		simWS := make(map[string]int, len(activeByWS))
		for k, v := range activeByWS {
			simWS[k] = v
		}
		queuePos := 0
		wsQueuePos := 0
		for _, q := range liveQueue {
			queuePos++
			if q.workspaceKey == workspaceKey {
				wsQueuePos++
			}
			if q.runID == runID {
				break
			}
			qGlobalOK := cfg.MaxConcurrentRuns == 0 || simGlobal < cfg.MaxConcurrentRuns
			qWSOK := cfg.MaxConcurrentPerWorkspace == 0 || simWS[q.workspaceKey] < cfg.MaxConcurrentPerWorkspace
			if qGlobalOK && qWSOK {
				simGlobal++
				simWS[q.workspaceKey]++
			}
		}

		globalOK := cfg.MaxConcurrentRuns == 0 || simGlobal < cfg.MaxConcurrentRuns
		wsOK := cfg.MaxConcurrentPerWorkspace == 0 || simWS[workspaceKey] < cfg.MaxConcurrentPerWorkspace
		if globalOK && wsOK {
			if _, err := conn.ExecContext(ctx, `DELETE FROM execution_queue WHERE run_id = ?`, runID); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO execution_slots (run_id, workspace_key, work_item_id, owner_pid, owner_identity, hostname, acquired_at, heartbeat_at, expires_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			`, runID, workspaceKey, workItemID, pid, ownerIdentity, host, nowISO, nowISO, expiresISO); err != nil {
				return err
			}
			attempt.acquired = true
			return nil
		}

		attempt.waitNote = formatSlotWaitNote(cfg, globalActive, activeByWS[workspaceKey], queuePos, wsQueuePos, wsOK)
		return nil
	})
	return attempt, err
}

func formatSlotWaitNote(cfg ConcurrencyConfig, globalActive, wsActive, queuePos, wsQueuePos int, wsOK bool) string {
	if !wsOK && cfg.MaxConcurrentPerWorkspace > 0 {
		if cfg.MaxConcurrentRuns > 0 {
			return fmt.Sprintf("排队等待执行槽位（当前项目 %d/%d · 全局 %d/%d · 排第 %d 位）", wsActive, cfg.MaxConcurrentPerWorkspace, globalActive, cfg.MaxConcurrentRuns, wsQueuePos)
		}
		return fmt.Sprintf("排队等待执行槽位（当前项目 %d/%d · 排第 %d 位）", wsActive, cfg.MaxConcurrentPerWorkspace, wsQueuePos)
	}
	return fmt.Sprintf("排队等待执行槽位（全局 %d/%d 执行中 · 排第 %d 位）", globalActive, cfg.MaxConcurrentRuns, queuePos)
}

func removeRunFromGlobalQueue(dbPath, runID string) {
	if strings.TrimSpace(dbPath) == "" || strings.TrimSpace(runID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	db, err := openGlobalSchedulerDB(ctx, dbPath)
	if err != nil {
		return
	}
	defer func() { _ = db.Close() }()
	_, _ = db.ExecContext(ctx, `DELETE FROM execution_queue WHERE run_id = ?`, runID)
}

func startExecutionSlot(dbPath, runID string) *ExecutionSlot {
	slot := &ExecutionSlot{
		dbPath: dbPath,
		runID:  runID,
		stopCh: make(chan struct{}),
	}
	go slot.heartbeatLoop()
	return slot
}

func (s *ExecutionSlot) heartbeatLoop() {
	ticker := time.NewTicker(defaultLeaseTTL / 3)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.touchHeartbeat()
		}
	}
}

func (s *ExecutionSlot) touchHeartbeat() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	db, err := openGlobalSchedulerDB(ctx, s.dbPath)
	if err != nil {
		return
	}
	defer func() { _ = db.Close() }()
	now := time.Now().UTC()
	_, _ = db.ExecContext(ctx, `
		UPDATE execution_slots SET heartbeat_at = ?, expires_at = ?
		WHERE run_id = ?
	`, now.Format(time.RFC3339Nano), now.Add(defaultLeaseTTL).Format(time.RFC3339Nano), s.runID)
}

// Release stops heartbeating and frees the execution slot owned by this run.
func (s *ExecutionSlot) Release() {
	if s == nil || strings.TrimSpace(s.dbPath) == "" {
		return
	}
	select {
	case <-s.stopCh:
	default:
		close(s.stopCh)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	db, err := openGlobalSchedulerDB(ctx, s.dbPath)
	if err != nil {
		return
	}
	defer func() { _ = db.Close() }()
	_, _ = db.ExecContext(ctx, `DELETE FROM execution_slots WHERE run_id = ?`, s.runID)
	_, _ = db.ExecContext(ctx, `DELETE FROM execution_queue WHERE run_id = ?`, s.runID)
}

// waitForExecutionSlot acquires a global/per-workspace execution slot before worktree creation
// or agent execution, pausing the run in "waiting" status when limits are saturated.
func waitForExecutionSlot(
	ctx context.Context,
	wfDB *sql.DB,
	run *RunRecord,
	workspaceRoot string,
	ignoreConcurrency bool,
	sleepFn func(ctx context.Context, d time.Duration) error,
	nowFn func() time.Time,
) (slot *ExecutionSlot, proceed bool, finalNote string) {
	if concurrencyControlDisabledInTest() {
		return nil, true, ""
	}
	dbPath, err := resolveGlobalSchedulerDBPath()
	if err != nil {
		return nil, true, ""
	}
	if sleepFn == nil {
		sleepFn = func(c context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-c.Done():
				return c.Err()
			case <-t.C:
				return nil
			}
		}
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	wsKey := resolveWorkspaceConcurrencyKey(workspaceRoot)
	waited := false
	lastSummary := ""

	for {
		if ctx.Err() != nil {
			removeRunFromGlobalQueue(dbPath, run.ID)
			run.Status = "stopped"
			run.StopReason = "context-cancelled"
			return nil, false, "run cancelled while waiting for execution slot"
		}
		if wfDB != nil {
			if fresh, err := loadRun(ctx, wfDB, run.ID); err == nil && fresh != nil && fresh.StopRequested {
				removeRunFromGlobalQueue(dbPath, run.ID)
				run.StopRequested = true
				run.StopReason = fresh.StopReason
				run.Status = "stopped"
				return nil, false, fmt.Sprintf("stopped while waiting for execution slot: %s", fresh.StopReason)
			}
		}

		attempt, err := tryAcquireExecutionSlot(ctx, dbPath, run.ID, wsKey, run.WorkItemID, ignoreConcurrency, nowFn())
		if err != nil {
			// Do not block execution permanently if global slot DB is temporarily unreadable.
			return nil, true, ""
		}
		if attempt.acquired {
			if waited || run.Status == "waiting" {
				run.Status = "running"
				run.SummaryText = "已获取执行槽位，开始执行"
				run.UpdatedAt = nowFn().UTC().Format(time.RFC3339Nano)
				if wfDB != nil {
					_ = updateRun(ctx, wfDB, *run)
				}
			}
			return startExecutionSlot(dbPath, run.ID), true, ""
		}

		waited = true
		if run.Status != "waiting" || attempt.waitNote != lastSummary {
			run.Status = "waiting"
			run.SummaryText = attempt.waitNote
			run.UpdatedAt = nowFn().UTC().Format(time.RFC3339Nano)
			if wfDB != nil {
				_ = updateRun(ctx, wfDB, *run)
			}
			lastSummary = attempt.waitNote
		}

		if err := sleepFn(ctx, defaultSlotPollInterval); err != nil {
			removeRunFromGlobalQueue(dbPath, run.ID)
			run.Status = "stopped"
			run.StopReason = "context-cancelled"
			return nil, false, "run cancelled while waiting for execution slot"
		}
	}
}
