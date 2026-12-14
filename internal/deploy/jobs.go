package deploy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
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

	mu   sync.Mutex
	jobs map[string]*jobRun
}

func NewJobManager() *JobManager { return &JobManager{} }

type jobRun struct {
	mu   sync.Mutex
	job  DeployJob
	tail []byte
}

func (r *jobRun) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(p)
	if n >= logTailBytes {
		r.tail = append(r.tail[:0], p[n-logTailBytes:]...)
	} else {
		r.tail = append(r.tail, p...)
		if len(r.tail) > logTailBytes {
			r.tail = r.tail[len(r.tail)-logTailBytes:]
		}
	}
	return n, nil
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
	job.LogTail = string(r.tail)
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
		return runCommand(cmd, log, log)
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
	r := &jobRun{job: job}
	m.mu.Lock()
	if m.jobs == nil {
		m.jobs = make(map[string]*jobRun)
	}
	m.jobs[id] = r
	m.mu.Unlock()

	finish := func() (DeployJob, error) {
		err := execute(ctx, t, action, run, r)
		r.mu.Lock()
		defer r.mu.Unlock()
		defer lock.Close()
		r.job.FinishedAt = time.Now().UTC()
		r.job.Status = JobSucceeded
		if err != nil {
			r.job.Status, r.job.Error = JobFailed, err.Error()
		}
		result := r.job
		result.LogTail = string(r.tail)
		return result, err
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
