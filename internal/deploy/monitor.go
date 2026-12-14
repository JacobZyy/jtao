package deploy

import (
	"context"
	"sync"
	"time"
)

// Monitor shares in-flight probes between status requests and overview streams.
// A server owns one monitor, including its jobs. Its zero value is ready to use.
type Monitor struct {
	Jobs JobManager

	mu     sync.Mutex
	probes map[probeKey]*targetProbe
	slots  chan struct{}
}

// A config edit or a new job must never reuse the previous installation probe.
type probeKey struct {
	target DeployTargetConfig
	jobID  string
}

type targetProbe struct {
	status    TargetStatus
	checkedAt time.Time
	done      chan struct{}
}

// Snapshot returns targets in config order. A positive maxAge allows serving
// stale results while refreshing. With zero maxAge it waits for fresh probes.
// If ctx expires, completed targets and live jobs are still returned.
func (m *Monitor) Snapshot(ctx context.Context, maxAge time.Duration) ([]TargetStatus, error) {
	targets, err := LoadTargets()
	if err != nil {
		return nil, err
	}
	processes := sync.OnceValues(func() (string, error) { return processList(context.Background()) })
	m.mu.Lock()
	if m.slots == nil {
		m.slots = make(chan struct{}, 4)
	}
	current := make(map[probeKey]*targetProbe, len(targets))
	ordered := make([]*targetProbe, 0, len(targets))
	var pending []<-chan struct{}
	for _, t := range targets {
		key := probeKey{target: t}
		job := m.Jobs.ActiveJob(t.ID)
		if job != nil {
			key.jobID = job.JobID
		}
		p := m.probes[key]
		if p == nil {
			p = &targetProbe{status: initialStatus(t)}
		}
		current[key] = p
		ordered = append(ordered, p)
		if job != nil && job.Status == JobRunning {
			continue
		}
		// Only the overview that starts a cold probe spends its wait budget.
		// Later polls can deliver job log updates while that probe is pending.
		wait := maxAge <= 0 || (p.done == nil && p.checkedAt.IsZero())
		if p.done == nil && time.Since(p.checkedAt) >= maxAge {
			p.done = make(chan struct{})
			go m.refresh(key, p, processes)
		}
		if wait && p.done != nil {
			pending = append(pending, p.done)
		}
	}
	m.probes = current
	m.mu.Unlock()

wait:
	for _, done := range pending {
		select {
		case <-done:
		case <-ctx.Done():
			break wait
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]TargetStatus, len(ordered))
	for i, p := range ordered {
		result[i] = p.status
		result[i].applyJob(m.Jobs.ActiveJob(p.status.ID))
	}
	return result, ctx.Err()
}

func (m *Monitor) refresh(key probeKey, p *targetProbe, processes func() (string, error)) {
	// The overview's short wait budget must not cancel a shared probe. Each
	// command has its own timeout and different targets can finish independently.
	m.slots <- struct{}{}
	defer func() { <-m.slots }()
	m.mu.Lock()
	if m.probes[key] != p {
		close(p.done)
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	status := evaluate(context.Background(), key.target, &m.Jobs, processes)
	m.mu.Lock()
	defer m.mu.Unlock()
	p.status, p.checkedAt = status, time.Now()
	close(p.done)
	p.done = nil
}
