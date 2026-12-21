package runner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func setupSingleBranchRefspecRepo(t *testing.T) (bare, primary, branch string) {
	t.Helper()
	bare = t.TempDir()
	integrationTestGit(t, bare, "init", "--bare")

	primary = initTestGitRepo(t)
	integrationTestGit(t, primary, "remote", "add", "origin", bare)
	integrationTestGit(t, primary, "checkout", "-b", "feature-9")
	commitIntegrationTestFile(t, primary, "base.txt", "base\n")
	integrationTestGit(t, primary, "push", "-u", "origin", "feature-9")

	branch = "feature-33"
	integrationTestGit(t, primary, "checkout", "-b", branch)
	integrationTestGit(t, primary, "push", "-u", "origin", branch)

	// Narrow remote.origin.fetch to single-branch feature-9 so feature-33 loses @{u}
	// and Git stops updating refs/remotes/origin/feature-33 on push/plain fetch.
	integrationTestGit(t, primary, "config", "remote.origin.fetch", "+refs/heads/feature-9:refs/remotes/origin/feature-9")
	return bare, primary, branch
}

func TestReconcilePrimaryGitSyncSingleBranchRefspecExternalPush(t *testing.T) {
	ResetRemoteGitSyncCacheForTest()
	defer ResetRemoteGitSyncCacheForTest()

	_, primary, branch := setupSingleBranchRefspecRepo(t)
	commitIntegrationTestFile(t, primary, "es-sync.txt", "fixed\n")
	headSHA := integrationTestGit(t, primary, "rev-parse", "HEAD")

	// External git push updates remote refs/heads/feature-33, but leaves local refs/remotes/origin/feature-33 stale.
	integrationTestGit(t, primary, "push", "-u", "origin", branch)

	localSync := InspectPrimaryGitSync(primary)
	if !localSync.HasRemote || localSync.Remote != "origin" || localSync.RemoteBranch != branch {
		t.Fatalf("expected origin/%s target, got %+v", branch, localSync)
	}
	if localSync.AheadCount == 0 || IsCommitPushed(primary, headSHA, localSync.RemoteRef) {
		t.Fatalf("expected stale local tracking ref before reconcile, got %+v", localSync)
	}

	reconciled := ReconcilePrimaryGitSync(context.Background(), localSync, RemoteSyncOptions{
		WaitBudget: 2 * time.Second,
	})
	if !reconciled.RemoteVerified || reconciled.RemoteHead != headSHA || reconciled.AheadCount != 0 {
		t.Fatalf("expected reconciled remote head %s with ahead=0, got %+v", headSHA, reconciled)
	}
	if !IsCommitPushed(primary, headSHA, reconciled.RemoteRef) {
		t.Fatalf("expected head %s to be reported pushed against reconciled remote head %s", headSHA, reconciled.RemoteRef)
	}
}

func TestPushPrimaryWorktreeAndFetchUpstreamUnderSingleBranchRefspec(t *testing.T) {
	ResetRemoteGitSyncCacheForTest()
	defer ResetRemoteGitSyncCacheForTest()

	ctx := context.Background()
	bare, primary, branch := setupSingleBranchRefspecRepo(t)

	// 1. External push already synced remote; PushPrimaryWorktree gets Everything up-to-date
	//    and MUST still sync local refs/remotes/origin/<branch> and cache.
	commitIntegrationTestFile(t, primary, "already-pushed.txt", "v1\n")
	head1 := integrationTestGit(t, primary, "rev-parse", "HEAD")
	integrationTestGit(t, primary, "push", "-u", "origin", branch)

	res1, err := PushPrimaryWorktree(ctx, primary)
	if err != nil {
		t.Fatalf("PushPrimaryWorktree up-to-date: %v", err)
	}
	if !res1.AlreadyUpToDate || res1.Branch != branch {
		t.Fatalf("expected AlreadyUpToDate=true on %s, got %+v", branch, res1)
	}
	afterLocal := InspectPrimaryGitSync(primary)
	if afterLocal.AheadCount != 0 || !IsCommitPushed(primary, head1, afterLocal.RemoteRef) {
		t.Fatalf("expected local tracking ref updated after up-to-date push, got %+v", afterLocal)
	}

	// 2. Peer pushes ahead on the same branch; FetchPrimaryUpstream MUST fetch via explicit refspec.
	peer := t.TempDir()
	integrationTestGit(t, peer, "clone", "--branch", branch, bare, ".")
	integrationTestGit(t, peer, "config", "user.name", "Peer")
	integrationTestGit(t, peer, "config", "user.email", "peer@example.com")
	commitIntegrationTestFile(t, peer, "peer.txt", "peer change\n")
	integrationTestGit(t, peer, "push", "origin", branch)
	peerHead := integrationTestGit(t, peer, "rev-parse", "HEAD")

	upstream := FetchPrimaryUpstream(ctx, primary)
	if upstream.FetchError != "" || upstream.UpstreamHead != peerHead || upstream.BehindCount != 1 {
		t.Fatalf("expected FetchPrimaryUpstream to see peerHead %s (behind=1), got %+v", peerHead, upstream)
	}

	// 3. Primary commits locally and calls PushPrimaryWorktree -> auto-fetches explicit refspec, rebases, pushes, and syncs ref.
	commitIntegrationTestFile(t, primary, "local.txt", "local change\n")
	localSHA := integrationTestGit(t, primary, "rev-parse", "HEAD")

	res2, err := PushPrimaryWorktree(ctx, primary)
	if err != nil {
		t.Fatalf("PushPrimaryWorktree auto-rebase under single-branch refspec: %v", err)
	}
	if !res2.RebasedOntoUpstream {
		t.Fatalf("expected RebasedOntoUpstream=true, got %+v", res2)
	}
	afterRebasePush := InspectPrimaryGitSync(primary)
	if afterRebasePush.AheadCount != 0 || !IsCommitPushed(primary, localSHA, afterRebasePush.RemoteRef) {
		t.Fatalf("expected rebased local commit %s pushed after PushPrimaryWorktree, got %+v", localSHA, afterRebasePush)
	}
}

func TestReconcilePrimaryGitSyncFetchesMissingRemoteObjects(t *testing.T) {
	ResetRemoteGitSyncCacheForTest()
	defer ResetRemoteGitSyncCacheForTest()

	bare, primary, branch := setupSingleBranchRefspecRepo(t)
	commitIntegrationTestFile(t, primary, "mine.txt", "my commit\n")
	mySHA := integrationTestGit(t, primary, "rev-parse", "HEAD")
	integrationTestGit(t, primary, "push", "-u", "origin", branch)

	// Peer pushes another commit on top of mySHA; primary never fetches it locally.
	peer := t.TempDir()
	integrationTestGit(t, peer, "clone", "--branch", branch, bare, ".")
	integrationTestGit(t, peer, "config", "user.name", "Peer")
	integrationTestGit(t, peer, "config", "user.email", "peer@example.com")
	commitIntegrationTestFile(t, peer, "peer-top.txt", "on top\n")
	integrationTestGit(t, peer, "push", "origin", branch)
	remoteTip := integrationTestGit(t, peer, "rev-parse", "HEAD")

	localSync := InspectPrimaryGitSync(primary)
	reconciled := ReconcilePrimaryGitSync(context.Background(), localSync, RemoteSyncOptions{
		WaitBudget: 3 * time.Second,
	})
	if !reconciled.RemoteVerified || reconciled.RemoteHead != remoteTip || reconciled.AheadCount != 0 {
		t.Fatalf("expected remoteTip %s fetched and reconciled, got %+v", remoteTip, reconciled)
	}
	if !IsCommitPushed(primary, mySHA, reconciled.RemoteRef) {
		t.Fatalf("expected mySHA %s to be ancestor of remoteTip %s", mySHA, remoteTip)
	}
}

func TestReconcilePrimaryGitSyncRemoteBranchAbsentAndSwitchedBranch(t *testing.T) {
	ResetRemoteGitSyncCacheForTest()
	defer ResetRemoteGitSyncCacheForTest()

	_, primary, branch := setupSingleBranchRefspecRepo(t)
	commitIntegrationTestFile(t, primary, "done.txt", "done\n")
	pushedSHA := integrationTestGit(t, primary, "rev-parse", "HEAD")
	integrationTestGit(t, primary, "push", "-u", "origin", branch)

	// Switch primary worktree to an unpushed new branch.
	integrationTestGit(t, primary, "checkout", "-b", "unpushed-branch")
	commitIntegrationTestFile(t, primary, "wip.txt", "wip\n")
	unpushedSHA := integrationTestGit(t, primary, "rev-parse", "HEAD")

	// 1. Inspecting switched-away pushed branch still resolves origin/feature-33 accurately.
	branchSync := InspectBranchGitSync(primary, branch)
	reconciledBranch := ReconcilePrimaryGitSync(context.Background(), branchSync, RemoteSyncOptions{
		WaitBudget: 2 * time.Second,
	})
	if !reconciledBranch.RemoteVerified || reconciledBranch.RemoteHead != pushedSHA {
		t.Fatalf("expected reconciled pushed branch %s at %s, got %+v", branch, pushedSHA, reconciledBranch)
	}
	if !IsCommitPushed(primary, pushedSHA, reconciledBranch.RemoteRef) {
		t.Fatalf("expected pushedSHA %s on switched-away branch %s to report pushed", pushedSHA, branch)
	}

	// 2. Unpushed branch absent on remote reports RemoteRef="" and not pushed.
	unpushedSync := InspectPrimaryGitSync(primary)
	reconciledUnpushed := ReconcilePrimaryGitSync(context.Background(), unpushedSync, RemoteSyncOptions{
		WaitBudget: 2 * time.Second,
	})
	if !reconciledUnpushed.RemoteVerified || reconciledUnpushed.RemoteHead != "" || reconciledUnpushed.RemoteRef != "" {
		t.Fatalf("expected absent remote branch to clear RemoteRef, got %+v", reconciledUnpushed)
	}
	if IsCommitPushed(primary, unpushedSHA, reconciledUnpushed.RemoteRef) {
		t.Fatalf("expected unpushedSHA not pushed when remote branch is absent")
	}
}

func TestRemoteGitSyncCacheTTLSingleFlightSWRBackoffAndGenerationGuard(t *testing.T) {
	primary := initTestGitRepo(t)
	head1 := integrationTestGit(t, primary, "rev-parse", "HEAD")
	commitIntegrationTestFile(t, primary, "next.txt", "next\n")
	head2 := integrationTestGit(t, primary, "rev-parse", "HEAD")

	baseSync := PrimaryGitSync{
		PrimaryWorktree: primary,
		Branch:          "main",
		Remote:          "origin",
		RemoteBranch:    "main",
		HasRemote:       true,
	}

	nowMu := sync.Mutex{}
	nowVal := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		nowMu.Lock()
		nowVal = nowVal.Add(d)
		nowMu.Unlock()
	}

	var calls atomic.Int32
	blockCh := make(chan struct{})
	probeResultMu := sync.Mutex{}
	nextRes := remoteProbeResult{Head: head1, Exists: true}
	var nextErr error

	cache := NewRemoteGitSyncCache(10*time.Second, 20*time.Second)
	cache.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return nowVal
	}
	cache.probeFn = func(_ context.Context, _, _, _ string) (remoteProbeResult, error) {
		calls.Add(1)
		<-blockCh
		probeResultMu.Lock()
		res, err := nextRes, nextErr
		probeResultMu.Unlock()
		return res, err
	}

	// 1. Single-flight deduplication across concurrent cold callers.
	var wg sync.WaitGroup
	results := make([]PrimaryGitSync, 4)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = cache.Reconcile(context.Background(), baseSync, RemoteSyncOptions{WaitBudget: 2 * time.Second})
		}(i)
	}
	time.Sleep(30 * time.Millisecond)
	close(blockCh)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("expected single-flight to invoke probe once, got %d", got)
	}
	for i, r := range results {
		if !r.RemoteVerified || r.RemoteHead != head1 {
			t.Fatalf("caller %d expected head1 %s, got %+v", i, head1, r)
		}
	}

	// 2. Within TTL: cache hit triggers zero probes.
	advance(5 * time.Second)
	hit := cache.Reconcile(context.Background(), baseSync, RemoteSyncOptions{WaitBudget: 2 * time.Second})
	if calls.Load() != 1 || hit.RemoteHead != head1 {
		t.Fatalf("expected TTL cache hit with 1 total probe, got calls=%d sync=%+v", calls.Load(), hit)
	}

	// 3. Stale-while-revalidate: after TTL expires, returns immediately with stale value while refreshing in background.
	advance(10 * time.Second)
	swrBlock := make(chan struct{})
	probeResultMu.Lock()
	nextRes = remoteProbeResult{Head: head2, Exists: true}
	probeResultMu.Unlock()
	cache.probeFn = func(_ context.Context, _, _, _ string) (remoteProbeResult, error) {
		calls.Add(1)
		<-swrBlock
		probeResultMu.Lock()
		res, err := nextRes, nextErr
		probeResultMu.Unlock()
		return res, err
	}

	start := time.Now()
	stale := cache.Reconcile(context.Background(), baseSync, RemoteSyncOptions{WaitBudget: 2 * time.Second})
	if time.Since(start) > 250*time.Millisecond {
		t.Fatalf("expected SWR to return immediately without blocking on refresh")
	}
	if stale.RemoteHead != head1 {
		t.Fatalf("expected stale head1 during SWR, got %+v", stale)
	}
	close(swrBlock)

	// Wait briefly for background refresh to store head2.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if updated := cache.ApplyCached(baseSync); updated.RemoteHead == head2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if updated := cache.ApplyCached(baseSync); updated.RemoteHead != head2 {
		t.Fatalf("expected background SWR to update cache to head2 %s, got %+v", head2, updated)
	}

	// 4. Generation guard: RecordVerifiedHead during an in-flight older probe must not be overwritten.
	advance(15 * time.Second)
	genBlock := make(chan struct{})
	genStarted := make(chan struct{})
	cache.probeFn = func(_ context.Context, _, _, _ string) (remoteProbeResult, error) {
		calls.Add(1)
		close(genStarted)
		<-genBlock
		return remoteProbeResult{Head: head1, Exists: true}, nil
	}
	_ = cache.Reconcile(context.Background(), baseSync, RemoteSyncOptions{WaitBudget: 0})
	<-genStarted
	cache.RecordVerifiedHead(primary, "origin", "main", head2)
	close(genBlock)
	time.Sleep(30 * time.Millisecond)
	if after := cache.ApplyCached(baseSync); after.RemoteHead != head2 {
		t.Fatalf("expected RecordVerifiedHead %s not to be overwritten by stale in-flight probe, got %+v", head2, after)
	}

	// 5. Error backoff prevents spamming remote after a failure.
	cache.Reset()
	var errCalls atomic.Int32
	cache.probeFn = func(_ context.Context, _, _, _ string) (remoteProbeResult, error) {
		errCalls.Add(1)
		return remoteProbeResult{}, errors.New("network unreachable")
	}
	_ = cache.Reconcile(context.Background(), baseSync, RemoteSyncOptions{WaitBudget: time.Second})
	_ = cache.Reconcile(context.Background(), baseSync, RemoteSyncOptions{WaitBudget: time.Second})
	if errCalls.Load() != 1 {
		t.Fatalf("expected error backoff to suppress immediate retry, got %d calls", errCalls.Load())
	}
	// Force=true bypasses backoff.
	_ = cache.Reconcile(context.Background(), baseSync, RemoteSyncOptions{WaitBudget: time.Second, Force: true})
	if errCalls.Load() != 2 {
		t.Fatalf("expected Force=true to bypass error backoff, got %d calls", errCalls.Load())
	}
}

func TestApplyCachedPrefersNewerRemoteHead(t *testing.T) {
	_, primary, branch := setupSingleBranchRefspecRepo(t)
	base := integrationTestGit(t, primary, "rev-parse", "HEAD")
	commitIntegrationTestFile(t, primary, "change.txt", "change\n")
	tip := integrationTestGit(t, primary, "rev-parse", "HEAD")
	integrationTestGit(t, primary, "push", "origin", branch)
	cache := NewRemoteGitSyncCache(0, 0)
	local := InspectPrimaryGitSync(primary)
	cache.RecordVerifiedHead(local.PrimaryWorktree, "origin", branch, tip)
	if local.AheadCount != 1 || local.RemoteRef == "" {
		t.Fatalf("expected tracking ref one commit behind, got %+v", local)
	}
	if got := cache.ApplyCached(local); !got.RemoteVerified || got.RemoteRef != tip || got.AheadCount != 0 {
		t.Fatalf("expected newer cached head %s, got %+v", tip, got)
	}

	// Simulate the tracking ref advancing during a pull while the cache still holds base.
	cache.RecordVerifiedHead(local.PrimaryWorktree, "origin", branch, base)
	integrationTestGit(t, primary, "fetch", "origin", branch+":refs/remotes/origin/"+branch)
	local = InspectPrimaryGitSync(primary)
	if local.AheadCount != 0 || local.RemoteRef == "" {
		t.Fatalf("expected up-to-date tracking ref, got %+v", local)
	}
	if got := cache.ApplyCached(local); got != local {
		t.Fatalf("stale cache changed local sync from %+v to %+v", local, got)
	}
}
