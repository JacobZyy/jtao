package deploy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/JacobZyy/jtao/internal/configfile"
)

const (
	JobRunning   = "running"
	JobSucceeded = "succeeded"
	JobFailed    = "failed"

	logTailBytes   = 16 << 10
	defaultTimeout = 10 * time.Minute
)

var (
	ErrTargetNotFound    = errors.New("deploy target not found")
	ErrJobRunning        = errors.New("deploy job already running")
	ErrActionUnavailable = errors.New("deploy action unavailable")
)

type DeployJob struct {
	JobID      string    `json:"jobId"`
	Action     string    `json:"action"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"startedAt"`
	FinishedAt time.Time `json:"finishedAt,omitzero"`
	Error      string    `json:"error,omitempty"`
	LogTail    string    `json:"logTail"`
}

// RestartFunc lets a host implement a native restart without embedding any
// platform-specific commands in deploy. Implementations must honor ctx.
type RestartFunc func(ctx context.Context, t DeployTargetConfig, log io.Writer) error

// JobManager holds the latest job per target. Its zero value is ready to use.
// Set any host restart hooks before accepting requests.
type JobManager struct {
	RestartSelf   RestartFunc
	RestartBridge RestartFunc

	mu        sync.Mutex
	jobs      map[string]*jobRun
	lifecycle context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	drained   chan struct{}
}

func NewJobManager() *JobManager { return &JobManager{} }

type jobRun struct {
	mu   sync.Mutex
	job  DeployJob
	path string
}

// Shutdown closes admission before waiting so no Add can race with Wait.
func (m *JobManager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	if m.drained == nil {
		m.drained = make(chan struct{})
		if m.cancel != nil {
			m.cancel()
		}
		go func() {
			m.wg.Wait()
			close(m.drained)
		}()
	}
	done := m.drained
	m.mu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func openJobLog(dir, id, jobID string) (*os.File, error) {
	dir = filepath.Join(dir, "deploy-logs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// Best-effort retention. The target lock protects this target's logs.
	entries, _ := os.ReadDir(dir)
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for _, entry := range entries {
		name := entry.Name()
		split := strings.LastIndexByte(name, '-')
		if split < 0 || name[:split] != id || !strings.HasSuffix(name, ".log") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
	return os.OpenFile(filepath.Join(dir, id+"-"+jobID+".log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0600)
}

func logTail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	buf := make([]byte, min(info.Size(), logTailBytes))
	n, _ := f.ReadAt(buf, info.Size()-int64(len(buf)))
	return string(buf[:n])
}

// ActiveJob returns a snapshot, retaining the terminal outcome until the next
// request so a polling client can observe even very short jobs.
func (m *JobManager) ActiveJob(targetID string) *DeployJob {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	r := m.jobs[targetID]
	m.mu.Unlock()
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	job := r.job
	if job.Status == JobRunning {
		job.LogTail = logTail(r.path)
	}
	return &job
}

func (m *JobManager) Install(targetID string) (DeployJob, error) {
	return m.run(context.Background(), targetID, "install", true)
}

func (m *JobManager) Restart(targetID string) (DeployJob, error) {
	return m.run(context.Background(), targetID, "restart", true)
}

// Run waits for the action and returns its final log and outcome. Unlike the
// asynchronous HTTP actions, it stops the command when the caller cancels.
func (m *JobManager) Run(ctx context.Context, targetID, action string) (DeployJob, error) {
	return m.run(ctx, targetID, action, false)
}

func shellAction(command string) RestartFunc {
	if strings.TrimSpace(command) == "" {
		return nil
	}
	return func(ctx context.Context, t DeployTargetConfig, log io.Writer) error {
		cmd := exec.CommandContext(ctx, "sh", "-c", command)
		cmd.Dir = t.WorkspacePath
		return runCommand(cmd, log, log, 8*time.Second)
	}
}

func (m *JobManager) restartAction(t DeployTargetConfig) RestartFunc {
	switch t.Actions.RestartMode {
	case RestartJtaoSelf:
		if m != nil && m.RestartSelf != nil {
			return m.RestartSelf
		}
	case RestartT3Bridge:
		if m != nil && m.RestartBridge != nil {
			return m.RestartBridge
		}
	case RestartCommand:
	default:
		// Neither "none" nor "manual_app" authorizes running a command.
		return nil
	}
	return shellAction(t.Actions.RestartCommand)
}

func lookupTarget(id string) (DeployTargetConfig, error) {
	if !targetIDPattern.MatchString(id) {
		return DeployTargetConfig{}, fmt.Errorf("%w id %q", ErrInvalidTarget, id)
	}
	targets, err := LoadTargets()
	if err != nil {
		return DeployTargetConfig{}, err
	}
	for _, t := range targets {
		if t.ID == id {
			return t.resolved()
		}
	}
	return DeployTargetConfig{}, fmt.Errorf("%w: %s", ErrTargetNotFound, id)
}

func (m *JobManager) run(ctx context.Context, id, action string, async bool) (DeployJob, error) {
	if err := ctx.Err(); err != nil {
		return DeployJob{}, err
	}
	t, err := lookupTarget(id)
	if err != nil {
		return DeployJob{}, err
	}
	var run RestartFunc
	switch action {
	case "install":
		run = shellAction(t.Actions.InstallCommand)
	case "restart":
		run = m.restartAction(t)
	}
	if run == nil {
		return DeployJob{}, fmt.Errorf("%w: %s for %s", ErrActionUnavailable, action, id)
	}
	// Different UI servers can share a state directory. Never queue a second
	// action behind the first or hold the shared state lock during a build.
	dir, err := configfile.ResolveStateDir()
	if err != nil {
		return DeployJob{}, err
	}
	lock, err := configfile.TryLock(filepath.Join(dir, fmt.Sprintf("deploy-%x", sha256.Sum256([]byte(id)))))
	if err != nil {
		return DeployJob{}, err
	}
	if lock == nil {
		return DeployJob{}, fmt.Errorf("%w: %s", ErrJobRunning, id)
	}
	job := DeployJob{JobID: rand.Text(), Action: action, Status: JobRunning, StartedAt: time.Now().UTC()}
	m.mu.Lock()
	if m.drained != nil {
		m.mu.Unlock()
		lock.Close()
		return DeployJob{}, context.Canceled
	}
	if m.lifecycle == nil {
		m.lifecycle, m.cancel = context.WithCancel(context.Background())
	}
	m.wg.Add(1)
	m.mu.Unlock()

	log, err := openJobLog(dir, id, job.JobID)
	if err != nil {
		lock.Close()
		m.wg.Done()
		return DeployJob{}, fmt.Errorf("open deploy log: %w", err)
	}
	r := &jobRun{job: job, path: log.Name()}
	m.mu.Lock()
	if m.jobs == nil {
		m.jobs = make(map[string]*jobRun)
	}
	m.jobs[id] = r
	m.mu.Unlock()

	finish := func() (DeployJob, error) {
		defer m.wg.Done()
		jobCtx := m.lifecycle
		if !async {
			// Preserve CLI deadlines and values alongside manager cancellation.
			var cancel context.CancelFunc
			jobCtx, cancel = context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(m.lifecycle, cancel)
			defer stop()
			if m.lifecycle.Err() != nil {
				cancel()
			}
		}
		// Pass the actual file through to os/exec so children inherit a
		// regular descriptor even if the UI exits unexpectedly.
		err := execute(jobCtx, t, action, run, log)
		log.Close()
		r.mu.Lock()
		defer r.mu.Unlock()
		defer lock.Close()
		r.job.FinishedAt = time.Now().UTC()
		r.job.Status = JobSucceeded
		if err != nil {
			r.job.Status, r.job.Error = JobFailed, err.Error()
		}
		r.job.LogTail = logTail(r.path)
		return r.job, err
	}
	if !async {
		return finish()
	}
	go finish()
	return job, nil
}

func execute(parent context.Context, t DeployTargetConfig, action string, run RestartFunc, log io.Writer) error {
	timeout := defaultTimeout
	if t.Actions.TimeoutSec > 0 {
		timeout = time.Duration(t.Actions.TimeoutSec) * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	// Record only the revision observed before the build. A later HEAD must
	// still be reported as pending if the workspace advances during install.
	var head DeployCommit
	if action == "install" {
		var err error
		head, err = readHead(ctx, t.WorkspacePath)
		if err != nil {
			return err
		}
	}
	err := run(ctx, t, log)
	if parent.Err() != nil {
		return parent.Err()
	}
	if ctx.Err() != nil {
		return fmt.Errorf("%s timed out after %s: %w", action, timeout, ctx.Err())
	}
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	if action == "install" {
		return recordInstall(t, head.Hash)
	}
	return nil
}
