package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	defaultGitRemoteProbeTimeout = 8 * time.Second
	defaultRemoteSyncFreshTTL    = 15 * time.Second
	defaultRemoteSyncErrorTTL    = 30 * time.Second
)

// RemoteSyncOptions controls how remote branch reconciliation handles cache freshness and waiting.
type RemoteSyncOptions struct {
	// WaitBudget bounds how long reconciliation waits for cold or forced remote probes.
	// WaitBudget <= 0 makes reconciliation strictly non-blocking (stale-while-revalidate).
	WaitBudget time.Duration
	// Force bypasses fresh TTL cache entries and starts a new remote probe.
	Force bool
}

type remoteSyncKey struct {
	primaryDir   string
	remote       string
	remoteBranch string
}

type remoteProbeResult struct {
	Head   string
	Exists bool
}

type remoteSyncEntry struct {
	known       bool
	result      remoteProbeResult
	fetchedAt   time.Time
	attemptedAt time.Time
	lastErr     string
	inFlight    bool
	done        chan struct{}
	generation  uint64
}

type remoteProbeFunc func(ctx context.Context, primaryDir, remote, remoteBranch string) (remoteProbeResult, error)

// RemoteGitSyncCache caches real remote branch heads probed via `git ls-remote`
// (fetching only when a remote tip commit is absent locally) with single-flight
// deduplication, TTL, error backoff, and stale-while-revalidate support.
type RemoteGitSyncCache struct {
	mu       sync.Mutex
	entries  map[remoteSyncKey]*remoteSyncEntry
	freshTTL time.Duration
	errorTTL time.Duration
	now      func() time.Time
	probeFn  remoteProbeFunc
}

var defaultRemoteGitSyncCache = NewRemoteGitSyncCache(defaultRemoteSyncFreshTTL, defaultRemoteSyncErrorTTL)

// NewRemoteGitSyncCache creates a cache for remote branch head reconciliation.
func NewRemoteGitSyncCache(freshTTL, errorTTL time.Duration) *RemoteGitSyncCache {
	if freshTTL <= 0 {
		freshTTL = defaultRemoteSyncFreshTTL
	}
	if errorTTL <= 0 {
		errorTTL = defaultRemoteSyncErrorTTL
	}
	return &RemoteGitSyncCache{
		entries:  make(map[remoteSyncKey]*remoteSyncEntry),
		freshTTL: freshTTL,
		errorTTL: errorTTL,
		now:      time.Now,
		probeFn:  probePrimaryRemoteBranch,
	}
}

// ResetRemoteGitSyncCacheForTest clears the process-wide remote sync cache in tests.
func ResetRemoteGitSyncCacheForTest() {
	defaultRemoteGitSyncCache.Reset()
}

// Reset removes all cached entries.
func (c *RemoteGitSyncCache) Reset() {
	c.mu.Lock()
	c.entries = make(map[remoteSyncKey]*remoteSyncEntry)
	c.mu.Unlock()
}

// ApplyCachedRemoteGitSync overlays any already-cached verified remote branch head
// onto sync without triggering network I/O or background probes.
func ApplyCachedRemoteGitSync(sync PrimaryGitSync) PrimaryGitSync {
	return defaultRemoteGitSyncCache.ApplyCached(sync)
}

// RecordVerifiedRemoteHead records an authoritative remote branch head (for example
// immediately after a successful push or explicit fetch).
func RecordVerifiedRemoteHead(primaryDir, remote, remoteBranch, headSHA string) {
	defaultRemoteGitSyncCache.RecordVerifiedHead(primaryDir, remote, remoteBranch, headSHA)
}

// ReconcilePrimaryGitSync aligns one PrimaryGitSync with the real remote branch head
// using the default single-flight TTL cache.
func ReconcilePrimaryGitSync(ctx context.Context, sync PrimaryGitSync, opts RemoteSyncOptions) PrimaryGitSync {
	out := defaultRemoteGitSyncCache.ReconcileBatch(ctx, []PrimaryGitSync{sync}, opts)
	return out[0]
}

// ReconcilePrimaryGitSyncBatch aligns multiple PrimaryGitSync records in parallel
// while deduplicating probes for the same (primaryDir, remote, remoteBranch).
func ReconcilePrimaryGitSyncBatch(ctx context.Context, syncs []PrimaryGitSync, opts RemoteSyncOptions) []PrimaryGitSync {
	return defaultRemoteGitSyncCache.ReconcileBatch(ctx, syncs, opts)
}

// ApplyCached overlays any known cached remote result onto sync without network I/O.
func (c *RemoteGitSyncCache) ApplyCached(sync PrimaryGitSync) PrimaryGitSync {
	key, ok := buildRemoteSyncKey(sync)
	if !ok {
		return sync
	}
	c.mu.Lock()
	entry := c.entries[key]
	if entry == nil || !entry.known {
		c.mu.Unlock()
		return sync
	}
	res := entry.result
	c.mu.Unlock()
	return applyRemoteProbeResult(sync, res)
}

// RecordVerifiedHead records a verified remote branch head and supersedes any older in-flight probe.
func (c *RemoteGitSyncCache) RecordVerifiedHead(primaryDir, remote, remoteBranch, headSHA string) {
	key, ok := makeRemoteSyncKey(primaryDir, remote, remoteBranch)
	if !ok {
		return
	}
	headSHA = strings.TrimSpace(headSHA)
	now := c.now()

	c.mu.Lock()
	entry := c.entries[key]
	if entry == nil {
		entry = &remoteSyncEntry{}
		c.entries[key] = entry
	}
	entry.generation++
	entry.known = true
	entry.result = remoteProbeResult{Head: headSHA, Exists: headSHA != ""}
	entry.fetchedAt = now
	entry.attemptedAt = now
	entry.lastErr = ""
	c.mu.Unlock()
}

// Reconcile aligns a single PrimaryGitSync with the real remote branch head.
func (c *RemoteGitSyncCache) Reconcile(ctx context.Context, sync PrimaryGitSync, opts RemoteSyncOptions) PrimaryGitSync {
	return c.ReconcileBatch(ctx, []PrimaryGitSync{sync}, opts)[0]
}

// ReconcileBatch aligns multiple PrimaryGitSync items in parallel with single-flight deduplication.
func (c *RemoteGitSyncCache) ReconcileBatch(ctx context.Context, syncs []PrimaryGitSync, opts RemoteSyncOptions) []PrimaryGitSync {
	if len(syncs) == 0 {
		return nil
	}
	out := make([]PrimaryGitSync, len(syncs))
	copy(out, syncs)

	waitSeen := make(map[remoteSyncKey]struct{})
	var waitChans []chan struct{}
	now := c.now()

	c.mu.Lock()
	for _, sync := range out {
		key, ok := buildRemoteSyncKey(sync)
		if !ok {
			continue
		}
		entry := c.entries[key]
		if entry == nil {
			entry = &remoteSyncEntry{}
			c.entries[key] = entry
		}

		freshHit := !opts.Force && entry.known && now.Sub(entry.fetchedAt) < c.freshTTL
		errorBackoff := !opts.Force && entry.lastErr != "" && now.Sub(entry.attemptedAt) < c.errorTTL
		if freshHit || errorBackoff {
			continue
		}

		shouldWait := opts.WaitBudget > 0 && (opts.Force || !entry.known)
		if !entry.inFlight {
			entry.inFlight = true
			entry.done = make(chan struct{})
			startedGen := entry.generation
			done := entry.done
			go c.runProbe(key, entry, startedGen, done)
		}
		if shouldWait && entry.done != nil {
			if _, seen := waitSeen[key]; !seen {
				waitSeen[key] = struct{}{}
				waitChans = append(waitChans, entry.done)
			}
		}
	}
	c.mu.Unlock()

	if len(waitChans) > 0 && opts.WaitBudget > 0 {
		waitForProbeChans(ctx, waitChans, opts.WaitBudget)
	}

	c.mu.Lock()
	results := make(map[remoteSyncKey]remoteProbeResult, len(out))
	for _, sync := range out {
		key, ok := buildRemoteSyncKey(sync)
		if !ok {
			continue
		}
		if entry := c.entries[key]; entry != nil && entry.known {
			results[key] = entry.result
		}
	}
	c.mu.Unlock()

	for i, sync := range out {
		key, ok := buildRemoteSyncKey(sync)
		if !ok {
			continue
		}
		if res, found := results[key]; found {
			out[i] = applyRemoteProbeResult(sync, res)
		}
	}
	return out
}

func (c *RemoteGitSyncCache) runProbe(key remoteSyncKey, entry *remoteSyncEntry, startedGen uint64, done chan struct{}) {
	defer close(done)

	probeCtx, cancel := context.WithTimeout(context.Background(), defaultGitRemoteProbeTimeout+defaultGitFetchTimeout)
	defer cancel()

	res, err := c.probeFn(probeCtx, key.primaryDir, key.remote, key.remoteBranch)
	finishedAt := c.now()

	c.mu.Lock()
	if entry.generation == startedGen {
		entry.attemptedAt = finishedAt
		if err == nil {
			entry.known = true
			entry.result = res
			entry.fetchedAt = finishedAt
			entry.lastErr = ""
		} else {
			entry.lastErr = err.Error()
		}
	}
	if entry.done == done {
		entry.inFlight = false
		entry.done = nil
	}
	c.mu.Unlock()
}

func waitForProbeChans(ctx context.Context, chans []chan struct{}, budget time.Duration) {
	timer := time.NewTimer(budget)
	defer timer.Stop()
	for _, ch := range chans {
		select {
		case <-ch:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func buildRemoteSyncKey(sync PrimaryGitSync) (remoteSyncKey, bool) {
	if !sync.HasRemote {
		return remoteSyncKey{}, false
	}
	return makeRemoteSyncKey(sync.PrimaryWorktree, sync.Remote, sync.RemoteBranch)
}

func makeRemoteSyncKey(primaryDir, remote, remoteBranch string) (remoteSyncKey, bool) {
	primaryDir = strings.TrimSpace(primaryDir)
	remote = strings.TrimSpace(remote)
	remoteBranch = strings.TrimSpace(remoteBranch)
	if primaryDir == "" || remote == "" || remoteBranch == "" {
		return remoteSyncKey{}, false
	}
	return remoteSyncKey{
		primaryDir:   filepath.Clean(primaryDir),
		remote:       remote,
		remoteBranch: remoteBranch,
	}, true
}

func applyRemoteProbeResult(sync PrimaryGitSync, res remoteProbeResult) PrimaryGitSync {
	head := strings.TrimSpace(res.Head)
	// A local fetch or pull can advance the tracking ref while the cache is still fresh.
	if res.Exists && head != "" && sync.RemoteRef != "" && sync.RemoteRef != head {
		localHead, err := runGit(sync.PrimaryWorktree, "rev-parse", "--verify", "--quiet", sync.RemoteRef+"^{commit}")
		if err == nil && localHead != head {
			if older, _ := gitCommitIsAncestor(sync.PrimaryWorktree, head, localHead); older {
				return sync
			}
		}
	}

	sync.RemoteVerified = true
	localRev := resolveLocalBranchRev(sync.PrimaryWorktree, sync.Branch)
	if !res.Exists || head == "" {
		sync.RemoteHead = ""
		sync.RemoteRef = ""
		if localRev != "" {
			sync.AheadCount = countRevAhead(sync.PrimaryWorktree, localRev, "")
		} else {
			sync.AheadCount = 0
		}
		return sync
	}
	sync.RemoteHead = head
	sync.RemoteRef = sync.RemoteHead
	if localRev != "" {
		sync.AheadCount = countRevAhead(sync.PrimaryWorktree, localRev, sync.RemoteHead)
	} else {
		sync.AheadCount = 0
	}
	return sync
}

func resolveLocalBranchRev(primaryDir, branch string) string {
	primaryDir = strings.TrimSpace(primaryDir)
	branch = strings.TrimSpace(branch)
	if primaryDir == "" {
		return ""
	}
	if branch == "" {
		return "HEAD"
	}
	if headBranch, err := runGit(primaryDir, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil && strings.TrimSpace(headBranch) == branch {
		return "HEAD"
	}
	if _, err := runGit(primaryDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}"); err == nil {
		return "refs/heads/" + branch
	}
	return ""
}

func probePrimaryRemoteBranch(ctx context.Context, primaryDir, remote, remoteBranch string) (remoteProbeResult, error) {
	env := append(BuildAugmentedEnv(os.Environ(), ""), "GIT_TERMINAL_PROMPT=0")
	refName := "refs/heads/" + remoteBranch
	proc := ExecProcessGroup(ctx, "git", []string{"ls-remote", "--heads", remote, refName}, primaryDir, env, defaultGitRemoteProbeTimeout)
	if proc.StartFailed || proc.TimedOut || proc.Aborted || proc.ExitCode != 0 {
		detail := strings.TrimSpace(strings.TrimSpace(proc.Stdout) + "\n" + strings.TrimSpace(proc.Stderr))
		if detail == "" && proc.Err != nil {
			detail = proc.Err.Error()
		}
		return remoteProbeResult{}, fmt.Errorf("git ls-remote %s %s failed: %s", remote, refName, detail)
	}

	headSHA := parseLSRemoteBranchHead(proc.Stdout, remoteBranch)
	if headSHA == "" {
		return remoteProbeResult{Exists: false}, nil
	}

	// Fast path: remote tip commit already exists in local object database (zero local .git writes).
	if _, err := runGit(primaryDir, "rev-parse", "--verify", "--quiet", headSHA+"^{commit}"); err == nil {
		return remoteProbeResult{Head: headSHA, Exists: true}, nil
	}

	// Slow path: remote branch moved ahead with commits not yet fetched locally; fetch only that branch.
	refspec := fetchRemoteBranchRefspec(remote, remoteBranch)
	fetchProc := ExecProcessGroup(ctx, "git", []string{"fetch", "--no-tags", "--quiet", remote, refspec}, primaryDir, env, defaultGitFetchTimeout)
	if fetchProc.StartFailed || fetchProc.TimedOut || fetchProc.Aborted || fetchProc.ExitCode != 0 {
		detail := strings.TrimSpace(strings.TrimSpace(fetchProc.Stdout) + "\n" + strings.TrimSpace(fetchProc.Stderr))
		if detail == "" && fetchProc.Err != nil {
			detail = fetchProc.Err.Error()
		}
		return remoteProbeResult{}, fmt.Errorf("git fetch %s %s failed: %s", remote, refspec, detail)
	}

	if _, err := runGit(primaryDir, "rev-parse", "--verify", "--quiet", headSHA+"^{commit}"); err == nil {
		return remoteProbeResult{Head: headSHA, Exists: true}, nil
	}
	trackingRef := remoteTrackingRef(remote, remoteBranch)
	if fetchedHead, err := runGit(primaryDir, "rev-parse", "--verify", "--quiet", trackingRef+"^{commit}"); err == nil && strings.TrimSpace(fetchedHead) != "" {
		return remoteProbeResult{Head: strings.TrimSpace(fetchedHead), Exists: true}, nil
	}
	return remoteProbeResult{}, fmt.Errorf("fetched remote head %s for %s/%s is unavailable locally", shortSHA(headSHA), remote, remoteBranch)
}

func parseLSRemoteBranchHead(stdout, remoteBranch string) string {
	wantRef := "refs/heads/" + strings.TrimSpace(remoteBranch)
	for _, line := range strings.Split(stdout, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 {
			continue
		}
		if fields[1] == wantRef && isHexCommitSHA(fields[0]) {
			return fields[0]
		}
	}
	return ""
}

func isHexCommitSHA(raw string) bool {
	if len(raw) != 40 && len(raw) != 64 {
		return false
	}
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F') {
			continue
		}
		return false
	}
	return true
}
