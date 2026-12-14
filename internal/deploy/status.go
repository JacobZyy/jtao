package deploy

import (
	"context"
	"strings"
	"sync"
	"time"
)

const (
	SyncSynced          = "synced"
	SyncOutdated        = "outdated"
	SyncRestartRequired = "restart_required"
	SyncRunning         = "running"
	SyncFailed          = "failed"
	SyncUnknown         = "unknown"
)

type DeployTargetStatus struct {
	ID                  string         `json:"id"`
	Label               string         `json:"label"`
	WorkspacePath       string         `json:"workspacePath"`
	Kind                string         `json:"kind"`
	SyncState           string         `json:"syncState"`
	HeadCommit          string         `json:"headCommit"`
	HeadShortHash       string         `json:"headShortHash"`
	HeadSubject         string         `json:"headSubject"`
	HeadCommittedAt     time.Time      `json:"headCommittedAt,omitzero"`
	InstalledCommit     string         `json:"installedCommit"`
	InstalledShortHash  string         `json:"installedShortHash"`
	InstalledAt         time.Time      `json:"installedAt,omitzero"`
	PendingCommits      []DeployCommit `json:"pendingCommits"`
	PendingCount        int            `json:"pendingCount"`
	DirtyWorktree       bool           `json:"dirtyWorktree"`
	RunningVersionStale bool           `json:"runningVersionStale"`
	RunningDetail       string         `json:"runningDetail"`
	CanInstall          bool           `json:"canInstall"`
	CanRestart          bool           `json:"canRestart"`
	RestartMode         string         `json:"restartMode"`
	ActiveJob           *DeployJob     `json:"activeJob,omitempty"`
	Error               string         `json:"error,omitempty"`
}

// TargetStatus is the deploy status exposed in overview snapshots.
type TargetStatus = DeployTargetStatus

func initialStatus(t DeployTargetConfig) TargetStatus {
	s := TargetStatus{
		ID: t.ID, Label: t.Label, WorkspacePath: t.WorkspacePath, Kind: t.Kind,
		SyncState: SyncUnknown, PendingCommits: []DeployCommit{}, RestartMode: t.Actions.RestartMode,
	}
	if s.RestartMode == "" {
		s.RestartMode = RestartNone
	}
	return s
}

func (s *TargetStatus) applyJob(job *DeployJob) {
	s.ActiveJob = job
	if job == nil {
		return
	}
	switch job.Status {
	case JobRunning:
		s.SyncState = SyncRunning
		s.CanInstall, s.CanRestart = false, false
	case JobFailed:
		s.SyncState = SyncFailed
	}
}

// EvaluateAll preserves configuration order. A failed probe affects only
// that target. The optional process list is sampled once per evaluation.
func EvaluateAll(ctx context.Context, jobs *JobManager) ([]DeployTargetStatus, error) {
	targets, err := LoadTargets()
	if err != nil {
		return nil, err
	}
	processes := sync.OnceValues(func() (string, error) { return processList(ctx) })
	statuses := make([]DeployTargetStatus, 0, len(targets))
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		statuses = append(statuses, evaluate(ctx, t, jobs, processes))
	}
	return statuses, ctx.Err()
}

// EvaluateTarget never runs an install or restart. Pass nil for jobs to
// inspect an installation independently of an in-memory job manager.
func EvaluateTarget(ctx context.Context, t DeployTargetConfig, jobs *JobManager) DeployTargetStatus {
	return evaluate(ctx, t, jobs, func() (string, error) { return processList(ctx) })
}

func evaluate(ctx context.Context, t DeployTargetConfig, jobs *JobManager, processes func() (string, error)) DeployTargetStatus {
	s := initialStatus(t)
	if err := t.validate(); err != nil {
		s.Error = err.Error()
		return s
	}
	t, err := t.resolved()
	if err != nil {
		s.Error = err.Error()
		return s
	}
	s.WorkspacePath = t.WorkspacePath
	job := jobs.ActiveJob(t.ID)
	if job != nil && job.Status == JobRunning {
		s.applyJob(job)
		return s
	}
	s.CanRestart = jobs.restartAction(t) != nil
	if err := s.inspect(ctx, t, processes); err != nil {
		s.Error = err.Error()
	}
	s.applyJob(job)
	return s
}

func (s *DeployTargetStatus) inspect(ctx context.Context, t DeployTargetConfig, processes func() (string, error)) error {
	head, err := readHead(ctx, t.WorkspacePath)
	if err != nil {
		return err
	}
	s.HeadCommit, s.HeadShortHash = head.Hash, head.ShortHash
	s.HeadSubject, s.HeadCommittedAt = head.Subject, head.CommittedAt
	s.CanInstall = strings.TrimSpace(t.Actions.InstallCommand) != ""
	dirty, err := git(ctx, t.WorkspacePath, "status", "--porcelain=v1", "--untracked-files=normal")
	if err != nil {
		return err
	}
	s.DirtyWorktree = dirty != ""

	v, err := detect(ctx, t)
	if err != nil {
		return err
	}
	s.InstalledCommit, s.InstalledShortHash = v.commit, shortHash(v.commit)
	s.InstalledAt = v.installedAt
	if t.Detect.ProcessMatch != "" {
		list, err := processes()
		if err != nil {
			s.RunningDetail = err.Error()
		} else {
			s.RunningVersionStale, s.RunningDetail = runningStatus(list, t.Detect.ProcessMatch, v)
		}
	}

	outdated := v.commit != head.Hash
	if v.commit == "" {
		outdated = v.mtime.Before(head.CommittedAt)
	}
	switch {
	case outdated:
		s.SyncState = SyncOutdated
		return s.loadPending(ctx)
	case s.RunningVersionStale:
		s.SyncState = SyncRestartRequired
	default:
		s.SyncState = SyncSynced
	}
	return nil
}
