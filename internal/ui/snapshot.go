package ui

import (
	"context"
	"sync"
	"time"
)

// Each server shares work across requests. Only streams reuse completed
// results: a new GET must also observe changes made outside the UI.
type snapshotCache struct {
	mu      sync.Mutex
	entries map[OverviewOptions]*snapshotCall
}

type snapshotCall struct {
	done      chan struct{}
	cancel    context.CancelFunc
	waiters   int
	completed time.Time
	snap      OverviewSnapshot
	err       error
}

func (c *snapshotCache) invalidate() {
	c.mu.Lock()
	// Existing readers can finish, but their calls cannot repopulate the cache.
	clear(c.entries)
	c.mu.Unlock()
}

func (s *Server) snapshot(ctx context.Context, opts OverviewOptions, maxAge time.Duration) (OverviewSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return OverviewSnapshot{}, err
	}
	c := &s.snapshots
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[OverviewOptions]*snapshotCall)
	}
	call := c.entries[opts]
	if call == nil || (!call.completed.IsZero() && time.Since(call.completed) >= maxAge) {
		// No single subscriber owns the lifetime of a shared collection.
		work, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &snapshotCall{done: make(chan struct{}), cancel: cancel}
		c.entries[opts] = call
		go func() {
			defer cancel()
			call.snap, call.err = s.snapshotWithOptions(work, opts)
			c.mu.Lock()
			defer c.mu.Unlock()
			call.completed = time.Now()
			if c.entries[opts] == call {
				if call.err != nil {
					delete(c.entries, opts)
				} else if opts.RemoteSync.Force {
					// A successful remote refresh supersedes ordinary snapshots.
					clear(c.entries)
				}
			}
			close(call.done)
		}()
	}
	call.waiters++
	c.mu.Unlock()

	select {
	case <-ctx.Done():
	case <-call.done:
	}
	c.mu.Lock()
	call.waiters--
	if call.waiters == 0 && call.completed.IsZero() {
		if c.entries[opts] == call {
			delete(c.entries, opts)
		}
		call.cancel()
	}
	c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return OverviewSnapshot{}, err
	}
	return call.snap, call.err
}
