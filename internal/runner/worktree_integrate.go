package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	// DefaultIntegrationLockName aligns with Codex's repo-wide Worktree Integration Policy
	// so jtao and Codex concurrent tasks serialize integration cleanly on the same repository.
	DefaultIntegrationLockName = "codex-worktree-integration.lock"

	defaultIntegrationMaxAttempts = 5
	defaultLockWaitTimeout        = 2 * time.Minute
	defaultLockPollInterval       = 150 * time.Millisecond
	defaultStaleLockAge           = 15 * time.Minute
	defaultGitFetchTimeout        = 20 * time.Second
	defaultGitPushTimeout         = 60 * time.Second
	maxCherryUpstreamCommits      = 500
)

// IntegrateWorktreeInput configures commit + rebase-only integration from a source worktree
// back into the repository's primary worktree and its currently checked-out branch.
type IntegrateWorktreeInput struct {
	WorkspaceRoot   string
	Worktree        WorktreeHandle
	WorkItemID      string
	Title           string
	CommitMessage   string
	LockName        string
	MaxAttempts     int
	LockWaitTimeout time.Duration
}

// IntegrateWorktreeResult reports the outcome of advancing the primary worktree.
type IntegrateWorktreeResult struct {
	Status            string   `json:"status"` // integrated | noop | blocked | conflict | dirty-primary | stale-base
	CommitSHA         string   `json:"commitSha,omitempty"`
	CommitMessage     string   `json:"commitMessage,omitempty"`
	PrimaryBranch     string   `json:"primaryBranch,omitempty"`
	PrimaryHeadBefore string   `json:"primaryHeadBefore,omitempty"`
	PrimaryHeadAfter  string   `json:"primaryHeadAfter,omitempty"`
	CommittedFiles    []string `json:"committedFiles,omitempty"`
	ConflictFiles     []string `json:"conflictFiles,omitempty"`
	DirtyFiles        []string `json:"dirtyFiles,omitempty"`
	Reason            string   `json:"reason,omitempty"`
}

// WorktreeCommitState reports whether a source worktree is ready for integration.
type WorktreeCommitState struct {
	Status           string   `json:"status"` // ready | noop | dirty | rebase-in-progress | merge-commit | invalid-base | runtime-files
	SourceHead       string   `json:"sourceHead"`
	Base             string   `json:"base,omitempty"`
	PrimaryHead      string   `json:"primaryHead,omitempty"`
	Rebased          bool     `json:"rebased,omitempty"`
	UpstreamRef      string   `json:"upstreamRef,omitempty"`
	UpstreamHead     string   `json:"upstreamHead,omitempty"`
	UpstreamBehind   int      `json:"upstreamBehind,omitempty"`
	UpstreamDiverged bool     `json:"upstreamDiverged,omitempty"`
	DirtyFiles       []string `json:"dirtyFiles,omitempty"`
	Reason           string   `json:"reason,omitempty"`
}

// PrimaryUpstreamState captures the primary branch's remote-tracking relationship
// after a best-effort fetch of its upstream ref.
type PrimaryUpstreamState struct {
	Branch       string
	PrimaryHead  string
	Remote       string
	RemoteBranch string
	UpstreamRef  string
	UpstreamHead string
	MergeBase    string
	BehindCount  int
	AheadCount   int
	Diverged     bool
	FetchError   string
}

// WorktreeRebaseResult reports the outcome of a host-driven linear rebase inside a worktree.
type WorktreeRebaseResult struct {
	Status        string   `json:"status"` // rebased | up-to-date | conflict | failed
	NewHead       string   `json:"newHead,omitempty"`
	TargetRef     string   `json:"targetRef,omitempty"`
	TargetHead    string   `json:"targetHead,omitempty"`
	ConflictFiles []string `json:"conflictFiles,omitempty"`
	Detail        string   `json:"detail,omitempty"`
}

// PushWorktreeResult reports the outcome of pushing a repository's primary worktree branch.
type PushWorktreeResult struct {
	PrimaryWorktree     string `json:"primaryWorktree"`
	Branch              string `json:"branch"`
	Remote              string `json:"remote,omitempty"`
	AlreadyUpToDate     bool   `json:"alreadyUpToDate"`
	RebasedOntoUpstream bool   `json:"rebasedOntoUpstream,omitempty"`
	Output              string `json:"output,omitempty"`
}

// PrimaryGitSync describes the push/sync status of a repository's primary worktree
// (or a specific branch in that primary worktree).
type PrimaryGitSync struct {
	PrimaryWorktree string
	Branch          string
	Remote          string
	RemoteBranch    string
	RemoteRef       string
	RemoteHead      string
	HasRemote       bool
	RemoteVerified  bool
	AheadCount      int
}

// InspectPrimaryGitSync inspects the primary worktree's current branch and local
// remote-tracking ref without making any network calls.
func InspectPrimaryGitSync(workspacePath string) PrimaryGitSync {
	primaryDir, err := ResolvePrimaryWorktree(workspacePath)
	if err != nil {
		return PrimaryGitSync{}
	}
	branch, err := runGit(primaryDir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || strings.TrimSpace(branch) == "" {
		return PrimaryGitSync{PrimaryWorktree: primaryDir}
	}
	return inspectPrimaryGitSyncForBranch(primaryDir, strings.TrimSpace(branch), "HEAD")
}

// InspectBranchGitSync inspects a specific branch in the repository's primary worktree
// using only local Git refs (zero network I/O). When branch is empty, it inspects HEAD.
func InspectBranchGitSync(workspacePath, branch string) PrimaryGitSync {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return InspectPrimaryGitSync(workspacePath)
	}
	primaryDir, err := ResolvePrimaryWorktree(workspacePath)
	if err != nil {
		return PrimaryGitSync{}
	}
	localRev := ""
	if headBranch, err := runGit(primaryDir, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil && strings.TrimSpace(headBranch) == branch {
		localRev = "HEAD"
	} else if _, err := runGit(primaryDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}"); err == nil {
		localRev = "refs/heads/" + branch
	}
	return inspectPrimaryGitSyncForBranch(primaryDir, branch, localRev)
}

func inspectPrimaryGitSyncForBranch(primaryDir, branch, localRev string) PrimaryGitSync {
	target := resolvePrimaryRemoteTarget(primaryDir, branch)
	sync := PrimaryGitSync{
		PrimaryWorktree: primaryDir,
		Branch:          branch,
		Remote:          target.Remote,
		RemoteBranch:    target.RemoteBranch,
		RemoteRef:       target.LocalRef,
		HasRemote:       target.Remote != "",
	}
	if localRev != "" && (sync.RemoteRef != "" || sync.HasRemote) {
		sync.AheadCount = countRevAhead(primaryDir, localRev, sync.RemoteRef)
	}
	return sync
}

type primaryRemoteTarget struct {
	Remote          string
	RemoteBranch    string
	LocalRef        string
	HasUpstreamRef  bool
	HasBranchConfig bool
}

func resolvePrimaryRemoteTarget(primaryDir, branch string) primaryRemoteTarget {
	branch = strings.TrimSpace(branch)
	if strings.TrimSpace(primaryDir) == "" || branch == "" {
		return primaryRemoteTarget{}
	}

	var target primaryRemoteTarget
	cfgRemote, _ := runGit(primaryDir, "config", "--get", "branch."+branch+".remote")
	cfgRemote = strings.TrimSpace(cfgRemote)
	cfgMerge, _ := runGit(primaryDir, "config", "--get", "branch."+branch+".merge")
	cfgMerge = strings.TrimSpace(cfgMerge)
	if cfgRemote != "" && cfgRemote != "." {
		target.HasBranchConfig = true
		target.Remote = cfgRemote
		target.RemoteBranch = strings.TrimPrefix(cfgMerge, "refs/heads/")
		if target.RemoteBranch == "" {
			target.RemoteBranch = branch
		}
	}

	if upstream, uErr := runGit(primaryDir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", branch+"@{u}"); uErr == nil && strings.TrimSpace(upstream) != "" {
		upstream = strings.TrimSpace(upstream)
		target.HasUpstreamRef = true
		target.LocalRef = upstream
		if target.Remote == "" {
			if slash := strings.IndexByte(upstream, '/'); slash > 0 && slash+1 < len(upstream) {
				target.Remote = upstream[:slash]
				target.RemoteBranch = upstream[slash+1:]
			}
		}
		return target
	}

	if target.Remote == "" {
		if _, rErr := runGit(primaryDir, "remote", "get-url", "origin"); rErr == nil {
			target.Remote = "origin"
			target.RemoteBranch = branch
		}
	}

	if target.Remote != "" && target.RemoteBranch != "" {
		candidateRef := remoteTrackingRef(target.Remote, target.RemoteBranch)
		if _, vErr := runGit(primaryDir, "rev-parse", "--verify", "--quiet", candidateRef+"^{commit}"); vErr == nil {
			target.LocalRef = candidateRef
		}
	}
	return target
}

func remoteTrackingRef(remote, remoteBranch string) string {
	remote = strings.TrimSpace(remote)
	remoteBranch = strings.TrimSpace(remoteBranch)
	if remote == "" || remoteBranch == "" {
		return ""
	}
	return "refs/remotes/" + remote + "/" + remoteBranch
}

func fetchRemoteBranchRefspec(remote, remoteBranch string) string {
	return "+refs/heads/" + strings.TrimSpace(remoteBranch) + ":" + remoteTrackingRef(remote, remoteBranch)
}

func countRevAhead(primaryDir, localRev, remoteRef string) int {
	revRange := localRev
	if strings.TrimSpace(remoteRef) != "" {
		revRange = strings.TrimSpace(remoteRef) + ".." + localRev
	}
	if count, ok := readGitRevCount(primaryDir, revRange); ok {
		return count
	}
	return 0
}

// IsCommitPushed reports whether commitSHA (or a patch-equivalent commit produced by
// rebase/cherry-pick) is already contained in remoteRef locally.
func IsCommitPushed(primaryDir, commitSHA, remoteRef string) bool {
	return isCommitContainedInRef(primaryDir, commitSHA, remoteRef)
}

// IsCommitOnHead reports whether commitSHA (or a patch-equivalent commit produced by
// rebase/cherry-pick) is reachable from the primary worktree's current HEAD.
func IsCommitOnHead(primaryDir, commitSHA string) bool {
	return isCommitContainedInRef(primaryDir, commitSHA, "HEAD")
}

func isCommitContainedInRef(primaryDir, commitSHA, targetRef string) bool {
	primaryDir = strings.TrimSpace(primaryDir)
	commitSHA = strings.TrimSpace(commitSHA)
	targetRef = strings.TrimSpace(targetRef)
	if primaryDir == "" || commitSHA == "" || targetRef == "" {
		return false
	}
	if _, err := runGit(primaryDir, "merge-base", "--is-ancestor", commitSHA, targetRef); err == nil {
		return true
	}
	return isPatchEquivalentInRef(primaryDir, commitSHA, targetRef)
}

func isPatchEquivalentInRef(primaryDir, commitSHA, targetRef string) bool {
	resolvedSHA, err := runGit(primaryDir, "rev-parse", "--verify", "--quiet", commitSHA+"^{commit}")
	if err != nil {
		return false
	}
	resolvedSHA = strings.TrimSpace(resolvedSHA)
	if resolvedSHA == "" {
		return false
	}

	limitArg := fmt.Sprintf("--max-count=%d", maxCherryUpstreamCommits+1)
	countOut, err := runGit(primaryDir, "rev-list", "--count", limitArg, resolvedSHA+".."+targetRef)
	if err != nil {
		return false
	}
	var upstreamCount int
	if _, scanErr := fmt.Sscanf(strings.TrimSpace(countOut), "%d", &upstreamCount); scanErr != nil {
		return false
	}
	if upstreamCount <= 0 || upstreamCount > maxCherryUpstreamCommits {
		return false
	}

	args := []string{"cherry", targetRef, resolvedSHA}
	if parentSHA, pErr := runGit(primaryDir, "rev-parse", "--verify", "--quiet", resolvedSHA+"^"); pErr == nil {
		if trimmedParent := strings.TrimSpace(parentSHA); trimmedParent != "" {
			args = append(args, trimmedParent)
		}
	}
	out, err := runGitRaw(primaryDir, args...)
	if err != nil {
		return false
	}
	want := "- " + resolvedSHA
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

// ResolvePrimaryWorktree returns the repository's primary (main) worktree directory
// whether dir is already the primary worktree or a linked worktree.
func ResolvePrimaryWorktree(dir string) (string, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return "", fmt.Errorf("workspace path is required")
	}
	raw, err := runGitRaw(trimmed, "worktree", "list", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("resolve primary worktree: %w", err)
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "worktree ") {
			primary := strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
			if primary != "" {
				return filepath.Clean(primary), nil
			}
		}
	}
	return "", fmt.Errorf("primary worktree not found for %s", trimmed)
}

// FetchPrimaryUpstream performs a best-effort fetch of the primary branch's
// upstream tracking branch (if any) and summarizes ahead/behind/diverged counts.
func FetchPrimaryUpstream(ctx context.Context, workspacePath string) PrimaryUpstreamState {
	primaryDir, err := ResolvePrimaryWorktree(workspacePath)
	if err != nil {
		return PrimaryUpstreamState{}
	}
	branch, primaryHead, err := readPrimaryWorktreeHead(primaryDir)
	if err != nil {
		return PrimaryUpstreamState{}
	}
	state := PrimaryUpstreamState{
		Branch:      branch,
		PrimaryHead: primaryHead,
	}

	target := resolvePrimaryRemoteTarget(primaryDir, branch)
	if target.Remote == "" || target.RemoteBranch == "" || (!target.HasUpstreamRef && !target.HasBranchConfig && target.LocalRef == "") {
		return state
	}
	state.Remote = target.Remote
	state.RemoteBranch = target.RemoteBranch
	state.UpstreamRef = target.LocalRef
	if state.UpstreamRef == "" {
		state.UpstreamRef = remoteTrackingRef(state.Remote, state.RemoteBranch)
	}

	env := append(BuildAugmentedEnv(os.Environ(), ""), "GIT_TERMINAL_PROMPT=0")
	refspec := fetchRemoteBranchRefspec(state.Remote, state.RemoteBranch)
	proc := ExecProcessGroup(ctx, "git", []string{"fetch", "--no-tags", "--quiet", state.Remote, refspec}, primaryDir, env, defaultGitFetchTimeout)
	if proc.StartFailed || proc.TimedOut || proc.Aborted || proc.ExitCode != 0 {
		detail := strings.TrimSpace(strings.TrimSpace(proc.Stdout) + "\n" + strings.TrimSpace(proc.Stderr))
		if detail == "" && proc.Err != nil {
			detail = proc.Err.Error()
		}
		state.FetchError = detail
	}

	upstreamHead, err := runGit(primaryDir, "rev-parse", "--verify", "--quiet", state.UpstreamRef+"^{commit}")
	if err != nil || strings.TrimSpace(upstreamHead) == "" {
		return state
	}
	state.UpstreamHead = strings.TrimSpace(upstreamHead)
	if state.FetchError == "" {
		RecordVerifiedRemoteHead(primaryDir, state.Remote, state.RemoteBranch, state.UpstreamHead)
	}

	if count, ok := readGitRevCount(primaryDir, primaryHead+".."+state.UpstreamHead); ok {
		state.BehindCount = count
	}
	if count, ok := readGitRevCount(primaryDir, state.UpstreamHead+".."+primaryHead); ok {
		state.AheadCount = count
	}
	if mb, mbErr := worktreeMergeBase(primaryDir, primaryHead, state.UpstreamHead); mbErr == nil {
		state.MergeBase = mb
	}
	state.Diverged = state.BehindCount > 0 && state.AheadCount > 0
	return state
}

func readGitRevCount(dir, revRange string) (int, bool) {
	out, err := runGit(dir, "rev-list", "--count", revRange)
	if err != nil {
		return 0, false
	}
	var count int
	if _, scanErr := fmt.Sscanf(strings.TrimSpace(out), "%d", &count); scanErr != nil || count < 0 {
		return 0, false
	}
	return count, true
}

// PushPrimaryWorktree runs `git push` from the repository's primary (main) worktree
// on its currently checked-out branch. When no upstream is configured yet, it uses
// `git push -u origin <branch>` if an `origin` remote exists. If the remote branch
// moved ahead cleanly without conflicts, it acquires the integration lock, fetches,
// rebases locally, and retries the push automatically.
func PushPrimaryWorktree(ctx context.Context, workspacePath string) (PushWorktreeResult, error) {
	primaryDir, err := ResolvePrimaryWorktree(workspacePath)
	if err != nil {
		return PushWorktreeResult{}, err
	}
	commonDir, err := ResolveGitCommonDir(primaryDir)
	if err != nil {
		return PushWorktreeResult{}, fmt.Errorf("resolve git common dir: %w", err)
	}

	branch, err := runGit(primaryDir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || strings.TrimSpace(branch) == "" {
		return PushWorktreeResult{}, fmt.Errorf("primary worktree %s is on a detached HEAD; checkout a branch before pushing", primaryDir)
	}

	lockDir := filepath.Join(commonDir, DefaultIntegrationLockName)
	releaseLock, err := acquireIntegrationLock(ctx, lockDir, "push:"+branch, primaryDir, defaultLockWaitTimeout)
	if err != nil {
		return PushWorktreeResult{}, fmt.Errorf("acquire integration lock: %w", err)
	}
	defer releaseLock()

	target := resolvePrimaryRemoteTarget(primaryDir, branch)
	if target.Remote == "" {
		return PushWorktreeResult{}, fmt.Errorf("branch %s has no upstream tracking branch and no origin remote is configured", branch)
	}
	remote := target.Remote
	remoteBranch := target.RemoteBranch
	if remoteBranch == "" {
		remoteBranch = branch
	}
	upstreamRef := target.LocalRef
	if upstreamRef == "" {
		upstreamRef = remoteTrackingRef(remote, remoteBranch)
	}

	var pushArgs []string
	switch {
	case target.HasUpstreamRef:
		pushArgs = []string{"push"}
	case remoteBranch == branch:
		pushArgs = []string{"push", "-u", remote, branch}
	default:
		pushArgs = []string{"push", "-u", remote, "HEAD:refs/heads/" + remoteBranch}
	}

	env := append(BuildAugmentedEnv(os.Environ(), ""), "GIT_TERMINAL_PROMPT=0")
	runPush := func() (string, error) {
		proc := ExecProcessGroup(ctx, "git", pushArgs, primaryDir, env, defaultGitPushTimeout)
		combined := strings.TrimSpace(strings.TrimSpace(proc.Stdout) + "\n" + strings.TrimSpace(proc.Stderr))
		if proc.StartFailed || proc.TimedOut || proc.Aborted || proc.ExitCode != 0 {
			detail := combined
			if detail == "" && proc.Err != nil {
				detail = proc.Err.Error()
			}
			return combined, fmt.Errorf("git %s failed in %s: %s", strings.Join(pushArgs, " "), primaryDir, detail)
		}
		return combined, nil
	}

	combined, pushErr := runPush()
	rebasedOntoUpstream := false
	if pushErr != nil && isNonFastForwardPushError(combined) && remote != "" && remoteBranch != "" {
		if hasTrackedDirtyChanges(primaryDir) {
			return PushWorktreeResult{}, fmt.Errorf("git push rejected (remote %s is ahead) and primary worktree %s has uncommitted tracked changes; commit or stash them before pushing", upstreamRef, primaryDir)
		}
		refspec := fetchRemoteBranchRefspec(remote, remoteBranch)
		fetchProc := ExecProcessGroup(ctx, "git", []string{"fetch", "--no-tags", "--quiet", remote, refspec}, primaryDir, env, defaultGitFetchTimeout)
		if fetchProc.StartFailed || fetchProc.TimedOut || fetchProc.Aborted || fetchProc.ExitCode != 0 {
			fetchDetail := strings.TrimSpace(strings.TrimSpace(fetchProc.Stdout) + "\n" + strings.TrimSpace(fetchProc.Stderr))
			if fetchDetail == "" && fetchProc.Err != nil {
				fetchDetail = fetchProc.Err.Error()
			}
			return PushWorktreeResult{}, fmt.Errorf("git push rejected and fetch %s %s failed: %s", remote, remoteBranch, fetchDetail)
		}

		rebaseTarget := upstreamRef
		if _, vErr := runGit(primaryDir, "rev-parse", "--verify", "--quiet", rebaseTarget+"^{commit}"); vErr != nil {
			rebaseTarget = "FETCH_HEAD"
		}
		if rebaseOut, rebaseErr := runGit(primaryDir, "rebase", "--no-autostash", rebaseTarget); rebaseErr != nil {
			conflictFiles := listConflictedFiles(primaryDir)
			if len(conflictFiles) == 0 {
				conflictFiles = parseConflictFilesFromOutput(rebaseOut + "\n" + rebaseErr.Error())
			}
			_, _ = runGit(primaryDir, "rebase", "--abort")
			if len(conflictFiles) > 0 {
				return PushWorktreeResult{}, fmt.Errorf("git push rejected (remote ahead) and auto-rebase onto %s conflicted in %s: %v", upstreamRef, strings.Join(conflictFiles, ", "), rebaseErr)
			}
			return PushWorktreeResult{}, fmt.Errorf("git push rejected (remote ahead) and auto-rebase onto %s failed: %v", upstreamRef, rebaseErr)
		}

		combined, pushErr = runPush()
		if pushErr != nil {
			return PushWorktreeResult{}, pushErr
		}
		rebasedOntoUpstream = true
	} else if pushErr != nil {
		return PushWorktreeResult{}, pushErr
	}

	if pushedHead, hErr := runGit(primaryDir, "rev-parse", "--verify", "HEAD"); hErr == nil && strings.TrimSpace(pushedHead) != "" && remote != "" && remoteBranch != "" {
		pushedHead = strings.TrimSpace(pushedHead)
		trackingRef := remoteTrackingRef(remote, remoteBranch)
		if currentTracked, _ := runGit(primaryDir, "rev-parse", "--verify", "--quiet", trackingRef+"^{commit}"); strings.TrimSpace(currentTracked) != pushedHead {
			_, _ = runGit(primaryDir, "update-ref", trackingRef, pushedHead)
		}
		RecordVerifiedRemoteHead(primaryDir, remote, remoteBranch, pushedHead)
	}

	upToDate := strings.Contains(strings.ToLower(combined), "everything up-to-date")
	return PushWorktreeResult{
		PrimaryWorktree:     primaryDir,
		Branch:              branch,
		Remote:              remote,
		AlreadyUpToDate:     upToDate,
		RebasedOntoUpstream: rebasedOntoUpstream,
		Output:              combined,
	}, nil
}

func isNonFastForwardPushError(output string) bool {
	lower := strings.ToLower(output)
	if strings.Contains(lower, "non-fast-forward") || strings.Contains(lower, "fetch first") {
		return true
	}
	return strings.Contains(lower, "rejected") &&
		(strings.Contains(lower, "behind its remote counterpart") || strings.Contains(lower, "failed to push some refs"))
}

func hasTrackedDirtyChanges(dir string) bool {
	if _, err := runGit(dir, "diff", "--quiet"); err != nil {
		return true
	}
	if _, err := runGit(dir, "diff", "--cached", "--quiet"); err != nil {
		return true
	}
	return false
}

type integrationLockOwner struct {
	PID           int    `json:"pid"`
	OwnerIdentity string `json:"ownerIdentity,omitempty"`
	Hostname      string `json:"hostname"`
	WorkItemID    string `json:"workItemId"`
	Worktree      string `json:"worktree"`
	AcquiredAt    string `json:"acquiredAt"`
}

// InspectWorktreeCommitState checks the worktree and its commits since initialHead.
// A ready result pins the source commit that can be passed to FastForwardPrimaryFromWorktree.
func InspectWorktreeCommitState(sourceDir, initialHead string) (WorktreeCommitState, error) {
	return inspectWorktreeCommitState(sourceDir, initialHead, "", PrimaryUpstreamState{})
}

// InspectWorktreeForIntegration checks only task commits, excluding primary commits
// already incorporated by a rebase.
func InspectWorktreeForIntegration(h WorktreeHandle) (WorktreeCommitState, error) {
	return InspectWorktreeForIntegrationWithUpstream(h, PrimaryUpstreamState{})
}

// InspectWorktreeForIntegrationWithUpstream checks task commits against both the
// local primary HEAD and any fetched remote upstream state.
func InspectWorktreeForIntegrationWithUpstream(h WorktreeHandle, upstream PrimaryUpstreamState) (WorktreeCommitState, error) {
	primaryDir, err := ResolvePrimaryWorktree(h.Path)
	if err != nil {
		return WorktreeCommitState{}, err
	}
	primaryHead, err := runGit(primaryDir, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return WorktreeCommitState{}, fmt.Errorf("read primary HEAD: %w", err)
	}
	return inspectWorktreeCommitState(h.Path, h.InitialHead, primaryHead, upstream)
}

func inspectWorktreeCommitState(sourceDir, initialHead, primaryHead string, upstream PrimaryUpstreamState) (WorktreeCommitState, error) {
	if strings.TrimSpace(sourceDir) == "" {
		return WorktreeCommitState{}, fmt.Errorf("source worktree path is required")
	}
	sourceHead, err := runGit(sourceDir, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return WorktreeCommitState{}, fmt.Errorf("read source HEAD: %w", err)
	}
	state := WorktreeCommitState{SourceHead: sourceHead, Base: initialHead, PrimaryHead: primaryHead}
	if IsRebaseInProgress(sourceDir) {
		state.Status = "rebase-in-progress"
		state.Reason = "source worktree has an unfinished rebase"
		return state, nil
	}
	state.DirtyFiles, err = listIntegrationDirtyFiles(sourceDir)
	if err != nil {
		return state, fmt.Errorf("inspect source worktree status: %w", err)
	}
	base, err := runGit(sourceDir, "rev-parse", "--verify", "--end-of-options", initialHead+"^{commit}")
	if err != nil {
		return state, fmt.Errorf("resolve initial HEAD: %w", err)
	}
	ancestor, err := gitCommitIsAncestor(sourceDir, base, sourceHead)
	if err != nil {
		return state, err
	}
	if primaryHead != "" && sourceHead != base {
		shared, err := worktreeMergeBase(sourceDir, primaryHead, sourceHead)
		if err != nil {
			return state, err
		}
		if shared != "" && shared != base {
			advanced, err := gitCommitIsAncestor(sourceDir, base, shared)
			if err != nil {
				return state, err
			}
			if advanced || (!ancestor && shared == primaryHead) {
				base, ancestor = shared, true
				state.Rebased = true
			}
		}
	}
	if upstream.BehindCount > 0 && upstream.UpstreamHead != "" {
		state.UpstreamRef = upstream.UpstreamRef
		state.UpstreamHead = upstream.UpstreamHead
		state.UpstreamBehind = upstream.BehindCount
		state.UpstreamDiverged = upstream.Diverged
		onUpstream, uErr := gitCommitIsAncestor(sourceDir, upstream.UpstreamHead, sourceHead)
		if uErr != nil {
			return state, uErr
		}
		if onUpstream {
			base, ancestor = upstream.UpstreamHead, true
			state.Rebased = true
		}
	}
	state.Base = base
	if len(state.DirtyFiles) > 0 {
		state.Status = "dirty"
		state.Reason = "source worktree has uncommitted changes"
		return state, nil
	}
	if sourceHead == base {
		state.Status = "noop"
		state.Reason = "no file changes or commits to integrate"
		return state, nil
	}
	if !ancestor {
		state.Status = "invalid-base"
		state.Reason = fmt.Sprintf("source HEAD %s does not descend from initial HEAD %s", shortSHA(sourceHead), shortSHA(base))
		return state, nil
	}
	mergeCommit, err := runGit(sourceDir, "rev-list", "--merges", "--max-count=1", base+".."+sourceHead)
	if err != nil {
		return state, fmt.Errorf("inspect source commit history: %w", err)
	}
	if mergeCommit != "" {
		state.Status = "merge-commit"
		state.Reason = fmt.Sprintf("source history contains merge commit %s", shortSHA(mergeCommit))
		return state, nil
	}
	if primaryHead != "" {
		runtimeCommit, err := runGit(sourceDir, "log", "--format=%H", "--max-count=1", base+".."+sourceHead, "--", ".jtao")
		if err != nil {
			return state, fmt.Errorf("inspect task commits for .jtao paths: %w", err)
		}
		if runtimeCommit != "" {
			state.Status = "runtime-files"
			state.Reason = fmt.Sprintf("task commit %s contains .jtao runtime files", shortSHA(runtimeCommit))
			return state, nil
		}
		if !state.Rebased {
			reflog, err := runGit(sourceDir, "reflog", "show", "--format=%gs", "HEAD")
			if err != nil {
				return state, fmt.Errorf("inspect worktree HEAD reflog: %w", err)
			}
			for entry := range strings.SplitSeq(reflog, "\n") {
				if strings.HasPrefix(entry, "rebase ") || strings.HasPrefix(entry, "rebase:") {
					state.Rebased = true
					break
				}
			}
		}
	}
	state.Status = "ready"
	return state, nil
}

// WorktreeNeedsRebase reports whether sourceDir's HEAD needs a rebase onto the remote
// upstream (when ahead of primary) or onto the primary branch HEAD.
func WorktreeNeedsRebase(sourceDir string, state WorktreeCommitState, upstream PrimaryUpstreamState) bool {
	if upstream.BehindCount > 0 && strings.TrimSpace(upstream.UpstreamHead) != "" {
		onUpstream, err := gitCommitIsAncestor(sourceDir, upstream.UpstreamHead, state.SourceHead)
		if err != nil || !onUpstream {
			return true
		}
		if upstream.Diverged {
			return !allLocalCommitsContainedInRef(sourceDir, upstream.MergeBase, upstream.PrimaryHead, state.SourceHead)
		}
		return false
	}
	if strings.TrimSpace(state.PrimaryHead) == "" {
		return false
	}
	onPrimary, err := gitCommitIsAncestor(sourceDir, state.PrimaryHead, state.SourceHead)
	return err != nil || !onPrimary
}

// RebaseWorktreeOntoTarget linearly rebases the worktree onto the latest remote upstream
// (preserving any unpushed local primary commits when diverged) or onto primary HEAD.
// On any conflict or failure, it aborts cleanly and restores the original source HEAD.
func RebaseWorktreeOntoTarget(sourceDir string, state WorktreeCommitState, upstream PrimaryUpstreamState) WorktreeRebaseResult {
	origHead := strings.TrimSpace(state.SourceHead)
	if strings.TrimSpace(sourceDir) == "" || origHead == "" {
		return WorktreeRebaseResult{Status: "failed", Detail: "source worktree and HEAD are required for rebase"}
	}

	var rebaseOut string
	var rebaseErr error
	targetRef := "primary HEAD"
	targetHead := strings.TrimSpace(state.PrimaryHead)

	if upstream.BehindCount > 0 && strings.TrimSpace(upstream.UpstreamHead) != "" {
		targetRef = upstream.UpstreamRef
		targetHead = strings.TrimSpace(upstream.UpstreamHead)

		onUpstream, err := gitCommitIsAncestor(sourceDir, targetHead, origHead)
		if err != nil {
			return WorktreeRebaseResult{Status: "failed", TargetRef: targetRef, TargetHead: targetHead, Detail: err.Error()}
		}
		if onUpstream {
			if !upstream.Diverged || allLocalCommitsContainedInRef(sourceDir, upstream.MergeBase, upstream.PrimaryHead, origHead) {
				return WorktreeRebaseResult{Status: "up-to-date", NewHead: origHead, TargetRef: targetRef, TargetHead: targetHead}
			}
		}

		if !upstream.Diverged {
			rebaseOut, rebaseErr = runGit(sourceDir, "rebase", "--onto", targetHead, state.Base, origHead)
		} else {
			if strings.TrimSpace(upstream.MergeBase) == "" {
				return WorktreeRebaseResult{
					Status:     "failed",
					TargetRef:  targetRef,
					TargetHead: targetHead,
					Detail:     "diverged primary and upstream branches have no common merge-base",
				}
			}
			primaryOnSource, pErr := gitCommitIsAncestor(sourceDir, upstream.PrimaryHead, origHead)
			if pErr != nil {
				return WorktreeRebaseResult{Status: "failed", TargetRef: targetRef, TargetHead: targetHead, Detail: pErr.Error()}
			}
			if primaryOnSource {
				rebaseOut, rebaseErr = runGit(sourceDir, "rebase", "--onto", targetHead, upstream.MergeBase, origHead)
			} else {
				rebaseOut, rebaseErr = runGit(sourceDir, "checkout", "--detach", upstream.PrimaryHead)
				if rebaseErr == nil {
					rebaseOut, rebaseErr = runGit(sourceDir, "rebase", "--onto", targetHead, upstream.MergeBase, upstream.PrimaryHead)
				}
				if rebaseErr == nil {
					var syncedPrimary string
					syncedPrimary, rebaseErr = runGit(sourceDir, "rev-parse", "HEAD")
					if rebaseErr == nil {
						rebaseOut, rebaseErr = runGit(sourceDir, "rebase", "--onto", syncedPrimary, state.Base, origHead)
					}
				}
			}
		}
	} else {
		if targetHead == "" {
			return WorktreeRebaseResult{Status: "up-to-date", NewHead: origHead, TargetRef: targetRef}
		}
		onPrimary, err := gitCommitIsAncestor(sourceDir, targetHead, origHead)
		if err != nil {
			return WorktreeRebaseResult{Status: "failed", TargetRef: targetRef, TargetHead: targetHead, Detail: err.Error()}
		}
		if onPrimary {
			return WorktreeRebaseResult{Status: "up-to-date", NewHead: origHead, TargetRef: targetRef, TargetHead: targetHead}
		}
		rebaseOut, rebaseErr = runGit(sourceDir, "rebase", "--onto", targetHead, state.Base, origHead)
	}

	if rebaseErr != nil {
		conflictFiles := listConflictedFiles(sourceDir)
		if len(conflictFiles) == 0 {
			conflictFiles = parseConflictFilesFromOutput(rebaseOut + "\n" + rebaseErr.Error())
		}
		_, _ = runGit(sourceDir, "rebase", "--abort")
		_, _ = runGit(sourceDir, "checkout", "--detach", origHead)

		detail := strings.TrimSpace(rebaseOut)
		if detail == "" {
			detail = rebaseErr.Error()
		}
		if len(conflictFiles) > 0 || isRebaseConflictText(rebaseOut+"\n"+rebaseErr.Error()) {
			return WorktreeRebaseResult{
				Status:        "conflict",
				TargetRef:     targetRef,
				TargetHead:    targetHead,
				ConflictFiles: conflictFiles,
				Detail:        detail,
			}
		}
		return WorktreeRebaseResult{
			Status:     "failed",
			TargetRef:  targetRef,
			TargetHead: targetHead,
			Detail:     detail,
		}
	}

	newHead, err := runGit(sourceDir, "rev-parse", "HEAD")
	if err != nil {
		return WorktreeRebaseResult{Status: "failed", TargetRef: targetRef, TargetHead: targetHead, Detail: fmt.Sprintf("read rebased HEAD: %v", err)}
	}
	return WorktreeRebaseResult{
		Status:     "rebased",
		NewHead:    newHead,
		TargetRef:  targetRef,
		TargetHead: targetHead,
	}
}

func isRebaseConflictText(raw string) bool {
	lower := strings.ToLower(raw)
	return strings.Contains(lower, "conflict") || strings.Contains(lower, "could not apply")
}

func allLocalCommitsContainedInRef(dir, mergeBase, localHead, targetRef string) bool {
	if strings.TrimSpace(mergeBase) == "" || strings.TrimSpace(localHead) == "" || strings.TrimSpace(targetRef) == "" {
		return false
	}
	out, err := runGitRaw(dir, "cherry", targetRef, localHead, mergeBase)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "+ ") {
			return false
		}
	}
	return true
}

func countUnmergedLocalCommits(dir, mergeBase, localHead, upstreamHead string) (int, error) {
	out, err := runGitRaw(dir, "cherry", upstreamHead, localHead, mergeBase)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "+ ") {
			count++
		}
	}
	return count, nil
}

func worktreeMergeBase(dir, a, b string) (string, error) {
	base, err := runGit(dir, "merge-base", a, b)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return "", nil
	}
	return base, err
}

// FastForwardPrimaryFromWorktree advances the primary worktree to a verified source commit.
// A stale base or dirty-primary result leaves the source available for another attempt.
func FastForwardPrimaryFromWorktree(ctx context.Context, sourceDir, sourceHead, workItemID string) (IntegrateWorktreeResult, error) {
	return AdvancePrimaryFromWorktree(ctx, sourceDir, sourceHead, workItemID, "", "")
}

// AdvancePrimaryFromWorktree advances the primary worktree to a verified source commit.
// When expectedPrimaryHead and upstreamHead are provided for a diverged upstream sync
// where sourceHead linearly incorporates both upstreamHead and all unpushed local primary
// commits, it atomically advances the primary branch via `git reset --merge` after
// verifying working-tree safety.
func AdvancePrimaryFromWorktree(ctx context.Context, sourceDir, sourceHead, workItemID, expectedPrimaryHead, upstreamHead string) (IntegrateWorktreeResult, error) {
	return advancePrimary(ctx, sourceDir, sourceHead, workItemID, expectedPrimaryHead, upstreamHead, false)
}

func AdvancePublishFromWorktree(ctx context.Context, sourceDir, sourceHead, workItemID string) (IntegrateWorktreeResult, error) {
	return advancePrimary(ctx, sourceDir, sourceHead, workItemID, "", "", true)
}

func advancePrimary(ctx context.Context, sourceDir, sourceHead, workItemID, expectedPrimaryHead, upstreamHead string, publish bool) (IntegrateWorktreeResult, error) {
	primaryDir, err := ResolvePrimaryWorktree(sourceDir)
	if err != nil {
		return IntegrateWorktreeResult{}, err
	}
	commonDir, err := ResolveGitCommonDir(primaryDir)
	if err != nil {
		return IntegrateWorktreeResult{}, fmt.Errorf("resolve git common dir: %w", err)
	}
	commit, err := runGit(sourceDir, "rev-parse", "--verify", "--end-of-options", sourceHead+"^{commit}")
	if err != nil {
		return IntegrateWorktreeResult{}, fmt.Errorf("resolve source commit: %w", err)
	}
	lockDir := filepath.Join(commonDir, DefaultIntegrationLockName)
	releaseLock, err := acquireIntegrationLock(ctx, lockDir, workItemID, sourceDir, defaultLockWaitTimeout)
	if err != nil {
		return IntegrateWorktreeResult{CommitSHA: commit}, fmt.Errorf("acquire integration lock: %w", err)
	}
	defer releaseLock()

	result, err := inspectFastForwardTarget(primaryDir, commit)
	if err != nil {
		return result, err
	}
	if result.Status != "" {
		if result.Status == "stale-base" && isVerifiedDivergedSync(primaryDir, result.PrimaryHeadBefore, commit, expectedPrimaryHead, upstreamHead) {
			return advanceDivergedPrimary(ctx, primaryDir, commit, result)
		}
		return result, nil
	}
	if len(result.DirtyFiles) > 0 {
		overlap, err := integrationPathsOverlap(primaryDir, result.PrimaryHeadBefore, commit, result.DirtyFiles)
		if err != nil {
			return result, err
		}
		if overlap {
			result.Status = "dirty-primary"
			result.Reason = fmt.Sprintf("primary worktree has uncommitted changes that overlap incoming commits (%s)", summarizeFileList(result.DirtyFiles))
			return result, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if publish && protectedBranch(result.PrimaryBranch) {
		if len(result.DirtyFiles) > 0 {
			result.Status = "dirty-primary"
			result.Reason = "cannot switch a dirty protected branch"
			return result, nil
		}
		result.PrimaryBranch, err = cutPublishBranch(primaryDir, result.PrimaryHeadBefore)
		if err != nil {
			return result, err
		}
	}
	_, advanceErr := runGit(primaryDir, "merge", "--ff-only", "--no-autostash", "--no-overwrite-ignore", commit)
	if advanceErr == nil {
		result.PrimaryHeadAfter, err = runGit(primaryDir, "rev-parse", "HEAD")
		if err != nil {
			return result, fmt.Errorf("read primary HEAD after fast-forward: %w", err)
		}
		if result.PrimaryHeadAfter == commit {
			result.Status = "integrated"
			result.Reason = fmt.Sprintf("fast-forwarded %s to %s", result.PrimaryBranch, shortSHA(commit))
			return result, nil
		}
		advanceErr = fmt.Errorf("primary HEAD is %s, expected %s", shortSHA(result.PrimaryHeadAfter), shortSHA(commit))
	}

	// Git operations outside the shared lock can change the HEAD or index before the update.
	latest, err := inspectFastForwardTarget(primaryDir, commit)
	if err != nil {
		return result, fmt.Errorf("fast-forward primary worktree: %w", errors.Join(advanceErr, err))
	}
	if latest.Status != "" {
		return latest, nil
	}
	if len(latest.DirtyFiles) > 0 {
		latest.Status = "dirty-primary"
		latest.Reason = fmt.Sprintf("fast-forward refused with uncommitted primary changes: %v", advanceErr)
		return latest, nil
	}
	return latest, fmt.Errorf("fast-forward primary worktree: %w", advanceErr)
}

func isVerifiedDivergedSync(primaryDir, primaryHead, commit, expectedPrimaryHead, upstreamHead string) bool {
	if strings.TrimSpace(expectedPrimaryHead) == "" || primaryHead != strings.TrimSpace(expectedPrimaryHead) {
		return false
	}
	upstreamHead = strings.TrimSpace(upstreamHead)
	if upstreamHead == "" {
		return false
	}
	onUpstream, err := gitCommitIsAncestor(primaryDir, upstreamHead, commit)
	if err != nil || !onUpstream {
		return false
	}
	mergeBase, err := worktreeMergeBase(primaryDir, primaryHead, upstreamHead)
	if err != nil || mergeBase == "" {
		return false
	}
	primaryAnc, err := gitCommitIsAncestor(primaryDir, primaryHead, upstreamHead)
	if err != nil || primaryAnc {
		return false
	}
	upstreamAnc, err := gitCommitIsAncestor(primaryDir, upstreamHead, primaryHead)
	if err != nil || upstreamAnc {
		return false
	}
	unmergedLocalCount, err := countUnmergedLocalCommits(primaryDir, mergeBase, primaryHead, upstreamHead)
	if err != nil {
		return false
	}
	if unmergedLocalCount > 0 && commit == upstreamHead {
		return false
	}
	replayedCount, ok := readGitRevCount(primaryDir, upstreamHead+".."+commit)
	if !ok || replayedCount < unmergedLocalCount {
		return false
	}
	return true
}

func advanceDivergedPrimary(ctx context.Context, primaryDir, commit string, result IntegrateWorktreeResult) (IntegrateWorktreeResult, error) {
	staged, err := runGit(primaryDir, "diff", "--cached", "--name-only")
	if err != nil {
		return result, fmt.Errorf("inspect primary staged index: %w", err)
	}
	if strings.TrimSpace(staged) != "" {
		result.Status = "dirty-primary"
		result.Reason = fmt.Sprintf("primary worktree has staged uncommitted changes (%s)", summarizeFileList(result.DirtyFiles))
		return result, nil
	}
	if len(result.DirtyFiles) > 0 {
		overlap, err := treeDiffPathsOverlap(primaryDir, result.PrimaryHeadBefore, commit, result.DirtyFiles)
		if err != nil {
			return result, err
		}
		if overlap {
			result.Status = "dirty-primary"
			result.Reason = fmt.Sprintf("primary worktree has uncommitted changes that overlap incoming commits (%s)", summarizeFileList(result.DirtyFiles))
			return result, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	_, advanceErr := runGit(primaryDir, "reset", "--merge", commit)
	if advanceErr == nil {
		result.PrimaryHeadAfter, err = runGit(primaryDir, "rev-parse", "HEAD")
		if err != nil {
			return result, fmt.Errorf("read primary HEAD after diverged sync: %w", err)
		}
		if result.PrimaryHeadAfter == commit {
			result.Status = "integrated"
			result.Reason = fmt.Sprintf("rebased %s onto upstream and advanced to %s", result.PrimaryBranch, shortSHA(commit))
			return result, nil
		}
		advanceErr = fmt.Errorf("primary HEAD is %s, expected %s", shortSHA(result.PrimaryHeadAfter), shortSHA(commit))
	}

	latest, inspectErr := inspectFastForwardTarget(primaryDir, commit)
	if inspectErr != nil {
		return result, fmt.Errorf("advance diverged primary worktree: %w", errors.Join(advanceErr, inspectErr))
	}
	if len(latest.DirtyFiles) > 0 {
		latest.Status = "dirty-primary"
		latest.Reason = fmt.Sprintf("fast-forward refused with uncommitted primary changes: %v", advanceErr)
		return latest, nil
	}
	return latest, fmt.Errorf("advance diverged primary worktree: %w", advanceErr)
}

func treeDiffPathsOverlap(dir, headA, headB string, dirtyFiles []string) (bool, error) {
	raw, err := runGitRaw(dir, "diff", "--name-only", "-z", "--no-renames", headA, headB, "--")
	if err != nil {
		return false, fmt.Errorf("list diverged diff paths: %w", err)
	}
	return pathsOverlapDirtyFiles(raw, dirtyFiles), nil
}

func pathsOverlapDirtyFiles(nullSeparatedPaths string, dirtyFiles []string) bool {
	for incoming := range strings.SplitSeq(nullSeparatedPaths, "\x00") {
		if incoming == "" {
			continue
		}
		for _, dirty := range dirtyFiles {
			if incoming == dirty || strings.HasPrefix(incoming, dirty+"/") || strings.HasPrefix(dirty, incoming+"/") {
				return true
			}
		}
	}
	return false
}

func inspectFastForwardTarget(primaryDir, commit string) (IntegrateWorktreeResult, error) {
	result := IntegrateWorktreeResult{CommitSHA: commit, CommitMessage: readCommitSubject(primaryDir, commit)}
	branch, head, err := readPrimaryWorktreeHead(primaryDir)
	if err != nil {
		return result, err
	}
	result.PrimaryBranch, result.PrimaryHeadBefore = branch, head
	result.DirtyFiles, err = listIntegrationDirtyFiles(primaryDir)
	if err != nil {
		return result, fmt.Errorf("inspect primary worktree status: %w", err)
	}
	if head == commit {
		result.Status = "noop"
		result.PrimaryHeadAfter = commit
		result.Reason = "primary worktree is already at the source commit"
		return result, nil
	}
	ancestor, err := gitCommitIsAncestor(primaryDir, head, commit)
	if err != nil {
		return result, err
	}
	if !ancestor {
		alreadyIntegrated, err := gitCommitIsAncestor(primaryDir, commit, head)
		if err != nil {
			return result, err
		}
		if alreadyIntegrated {
			result.Status = "noop"
			result.PrimaryHeadAfter = head
			result.Reason = "source commit is already in primary history"
			return result, nil
		}
		result.Status = "stale-base"
		result.Reason = fmt.Sprintf("primary HEAD %s is not an ancestor of source commit %s", shortSHA(head), shortSHA(commit))
	}
	return result, nil
}

func gitCommitIsAncestor(dir, ancestor, descendant string) (bool, error) {
	_, err := runGit(dir, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func listIntegrationDirtyFiles(dir string) ([]string, error) {
	// Keep both sides of renames and individual untracked paths for the overlap check.
	raw, err := runGitRaw(dir, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=all", "--ignore-submodules=none", "--", ":(top,exclude,literal).jtao")
	if err != nil {
		return nil, err
	}
	var files []string
	for entry := range strings.SplitSeq(raw, "\x00") {
		if len(entry) > 3 {
			files = append(files, entry[3:])
		}
	}
	return files, nil
}

func integrationPathsOverlap(dir, primaryHead, sourceHead string, dirtyFiles []string) (bool, error) {
	// Inspect each commit, including paths changed and later restored in the incoming range.
	raw, err := runGitRaw(dir, "log", "--format=", "--no-show-signature", "--name-only", "-z", "--no-renames", "--diff-merges=first-parent", primaryHead+".."+sourceHead, "--")
	if err != nil {
		return false, fmt.Errorf("list incoming commit paths: %w", err)
	}
	return pathsOverlapDirtyFiles(raw, dirtyFiles), nil
}

// IntegrateWorktree commits any pending worktree edits, acquires the repository integration lock,
// rebases only the task's commits onto the primary worktree's latest HEAD, and fast-forwards the
// primary worktree via `git rebase` (never `git merge`, never `git push`).
func IntegrateWorktree(ctx context.Context, in IntegrateWorktreeInput) (IntegrateWorktreeResult, error) {
	if !in.Worktree.Enabled || strings.TrimSpace(in.Worktree.Path) == "" {
		return IntegrateWorktreeResult{Status: "noop", Reason: "worktree not enabled"}, nil
	}
	if strings.TrimSpace(in.WorkspaceRoot) == "" {
		return IntegrateWorktreeResult{}, fmt.Errorf("workspaceRoot is required")
	}

	sourceDir := in.Worktree.Path
	primaryDir := in.WorkspaceRoot

	// 1. Commit any uncommitted task changes in the source worktree (excluding .jtao/ runtime files).
	committedFiles, sourceHead, err := commitPendingWorktreeChanges(sourceDir, in)
	if err != nil {
		return IntegrateWorktreeResult{
			Status: "blocked",
			Reason: fmt.Sprintf("commit worktree changes failed: %v", err),
		}, nil
	}

	baseCommit := strings.TrimSpace(in.Worktree.InitialHead)
	if baseCommit == "" {
		baseCommit = sourceHead
	}
	if sourceHead == baseCommit {
		return IntegrateWorktreeResult{
			Status: "noop",
			Reason: "no file changes or commits to integrate",
		}, nil
	}
	commitSubject := readCommitSubject(sourceDir, sourceHead)

	// 2. Acquire the repository-wide atomic integration lock under <git-common-dir>.
	commonDir, err := ResolveGitCommonDir(primaryDir)
	if err != nil {
		return IntegrateWorktreeResult{
			Status:        "blocked",
			CommitSHA:     sourceHead,
			CommitMessage: commitSubject,
			Reason:        fmt.Sprintf("resolve git common dir: %v", err),
		}, nil
	}
	lockName := strings.TrimSpace(in.LockName)
	if lockName == "" {
		lockName = DefaultIntegrationLockName
	}
	lockDir := filepath.Join(commonDir, lockName)
	lockTimeout := in.LockWaitTimeout
	if lockTimeout <= 0 {
		lockTimeout = defaultLockWaitTimeout
	}
	releaseLock, err := acquireIntegrationLock(ctx, lockDir, in.WorkItemID, sourceDir, lockTimeout)
	if err != nil {
		return IntegrateWorktreeResult{
			Status:         "blocked",
			CommitSHA:      sourceHead,
			CommitMessage:  commitSubject,
			CommittedFiles: committedFiles,
			Reason:         fmt.Sprintf("acquire integration lock %s: %v", lockName, err),
		}, nil
	}
	defer releaseLock()

	maxAttempts := in.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultIntegrationMaxAttempts
	}

	currentBase := baseCommit
	currentSourceHead := sourceHead

	for attempt := 0; attempt < maxAttempts; attempt++ {
		branch, primaryHead, dirtyFiles, inspectErr := inspectPrimaryWorktree(primaryDir)
		if inspectErr != nil {
			return IntegrateWorktreeResult{
				Status:         "blocked",
				CommitSHA:      currentSourceHead,
				CommitMessage:  commitSubject,
				CommittedFiles: committedFiles,
				Reason:         inspectErr.Error(),
			}, nil
		}
		if len(dirtyFiles) > 0 {
			return IntegrateWorktreeResult{
				Status:            "blocked",
				CommitSHA:         currentSourceHead,
				CommitMessage:     commitSubject,
				PrimaryBranch:     branch,
				PrimaryHeadBefore: primaryHead,
				CommittedFiles:    committedFiles,
				Reason: fmt.Sprintf(
					"worktree committed (%s) at %s, paused integration because primary worktree has uncommitted changes (%s); commit/clean primary worktree and resume to integrate",
					shortSHA(currentSourceHead), sourceDir, summarizeFileList(dirtyFiles),
				),
			}, nil
		}

		// Rebase only the task commits (currentBase..currentSourceHead) onto the latest primary HEAD.
		if currentBase != primaryHead {
			if rebaseOut, rebaseErr := runGit(sourceDir, "rebase", "--onto", primaryHead, currentBase, currentSourceHead); rebaseErr != nil {
				conflictFiles := listConflictedFiles(sourceDir)
				if len(conflictFiles) == 0 {
					conflictFiles = parseConflictFilesFromOutput(rebaseOut + "\n" + rebaseErr.Error())
				}
				_, _ = runGit(sourceDir, "rebase", "--abort")
				return IntegrateWorktreeResult{
					Status:            "conflict",
					CommitSHA:         currentSourceHead,
					CommitMessage:     commitSubject,
					PrimaryBranch:     branch,
					PrimaryHeadBefore: primaryHead,
					CommittedFiles:    committedFiles,
					ConflictFiles:     conflictFiles,
					Reason: fmt.Sprintf(
						"rebase onto primary %s (%s) conflicted; worktree preserved at %s (%v)",
						branch, shortSHA(primaryHead), sourceDir, rebaseErr,
					),
				}, nil
			}
			rebasedHead, headErr := runGit(sourceDir, "rev-parse", "HEAD")
			if headErr != nil {
				return IntegrateWorktreeResult{
					Status:         "blocked",
					CommitSHA:      currentSourceHead,
					CommitMessage:  commitSubject,
					PrimaryBranch:  branch,
					CommittedFiles: committedFiles,
					Reason:         fmt.Sprintf("read rebased HEAD: %v", headErr),
				}, nil
			}
			currentBase = primaryHead
			currentSourceHead = rebasedHead
		}

		// Re-verify primary cleanliness, branch identity, latest HEAD match, and ancestry right before advancing.
		branchAfter, headAfter, dirtyAfter, recheckErr := inspectPrimaryWorktree(primaryDir)
		if recheckErr != nil {
			return IntegrateWorktreeResult{
				Status:         "blocked",
				CommitSHA:      currentSourceHead,
				CommitMessage:  commitSubject,
				CommittedFiles: committedFiles,
				Reason:         recheckErr.Error(),
			}, nil
		}
		if len(dirtyAfter) > 0 {
			return IntegrateWorktreeResult{
				Status:            "blocked",
				CommitSHA:         currentSourceHead,
				CommitMessage:     commitSubject,
				PrimaryBranch:     branchAfter,
				PrimaryHeadBefore: headAfter,
				CommittedFiles:    committedFiles,
				Reason: fmt.Sprintf(
					"primary worktree became dirty before integration (%s); worktree preserved at %s",
					summarizeFileList(dirtyAfter), sourceDir,
				),
			}, nil
		}
		if branchAfter != branch {
			return IntegrateWorktreeResult{
				Status:            "blocked",
				CommitSHA:         currentSourceHead,
				CommitMessage:     commitSubject,
				PrimaryBranch:     branchAfter,
				PrimaryHeadBefore: headAfter,
				CommittedFiles:    committedFiles,
				Reason: fmt.Sprintf(
					"primary worktree branch changed unexpectedly (%s -> %s); worktree preserved at %s",
					branch, branchAfter, sourceDir,
				),
			}, nil
		}
		if headAfter != primaryHead {
			// Concurrent progress advanced primary HEAD: refresh and re-rebase cleanly.
			continue
		}
		if _, ancErr := runGit(primaryDir, "merge-base", "--is-ancestor", primaryHead, currentSourceHead); ancErr != nil {
			// Ancestry invalidated; loop to re-rebase onto latest HEAD.
			continue
		}

		// Fast-forward primary worktree via rebase (never git merge, never merge commit, never push).
		if _, ffErr := runGit(primaryDir, "rebase", currentSourceHead); ffErr != nil {
			_, _ = runGit(primaryDir, "rebase", "--abort")
			return IntegrateWorktreeResult{
				Status:            "blocked",
				CommitSHA:         currentSourceHead,
				CommitMessage:     commitSubject,
				PrimaryBranch:     branch,
				PrimaryHeadBefore: primaryHead,
				CommittedFiles:    committedFiles,
				Reason:            fmt.Sprintf("advance primary worktree via rebase failed; worktree preserved at %s (%v)", sourceDir, ffErr),
			}, nil
		}

		finalPrimaryHead, err := runGit(primaryDir, "rev-parse", "HEAD")
		if err != nil || finalPrimaryHead != currentSourceHead {
			return IntegrateWorktreeResult{
				Status:            "blocked",
				CommitSHA:         currentSourceHead,
				CommitMessage:     commitSubject,
				PrimaryBranch:     branch,
				PrimaryHeadBefore: primaryHead,
				PrimaryHeadAfter:  finalPrimaryHead,
				CommittedFiles:    committedFiles,
				Reason:            fmt.Sprintf("primary HEAD verification mismatch after rebase: got %s want %s", shortSHA(finalPrimaryHead), shortSHA(currentSourceHead)),
			}, nil
		}

		return IntegrateWorktreeResult{
			Status:            "integrated",
			CommitSHA:         currentSourceHead,
			CommitMessage:     readCommitSubject(primaryDir, finalPrimaryHead),
			PrimaryBranch:     branch,
			PrimaryHeadBefore: primaryHead,
			PrimaryHeadAfter:  finalPrimaryHead,
			CommittedFiles:    committedFiles,
			Reason:            fmt.Sprintf("rebased and integrated commit %s onto %s", shortSHA(currentSourceHead), branch),
		}, nil
	}

	return IntegrateWorktreeResult{
		Status:         "blocked",
		CommitSHA:      currentSourceHead,
		CommitMessage:  commitSubject,
		CommittedFiles: committedFiles,
		Reason:         fmt.Sprintf("primary HEAD kept advancing across %d rebase attempts; worktree preserved at %s", maxAttempts, sourceDir),
	}, nil
}

// CurrentGitBranch returns the name of the checked-out branch, or an error for a detached HEAD.
func CurrentGitBranch(dir string) (string, error) {
	ref, err := runGit(dir, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", fmt.Errorf("branch release requires a checked-out branch in %s: %w", dir, err)
	}
	return strings.TrimPrefix(ref, "refs/heads/"), nil
}

// CommitWorktreeRelease keeps verified changes on a named branch in the isolated worktree.
func CommitWorktreeRelease(wt WorktreeHandle, workItemID, title string) (string, error) {
	if !wt.Enabled || !IsLinkedWorktree(wt.Path) {
		return "", fmt.Errorf("branch release requires an isolated worktree")
	}
	if IsRebaseInProgress(wt.Path) {
		return "", fmt.Errorf("worktree has an unfinished rebase")
	}
	branch, _ := CurrentGitBranch(wt.Path)
	if !strings.HasPrefix(branch, "jtao/") {
		branch = "jtao/" + workItemID
		if refs, err := runGit(wt.Path, "for-each-ref", "--format=%(refname)", "refs/heads/"+branch); err == nil && refs != "" {
			branch += "-" + hashText(wt.Path)[:6]
		}
		if _, err := runGit(wt.Path, "switch", "-c", branch); err != nil {
			return "", err
		}
	}
	if _, _, err := commitPendingWorktreeChanges(wt.Path, IntegrateWorktreeInput{WorkItemID: workItemID, Title: title}); err != nil {
		return "", err
	}
	dirty, err := listIntegrationDirtyFiles(wt.Path)
	if err != nil {
		return "", err
	}
	if len(dirty) != 0 {
		return "", fmt.Errorf("release branch has uncommitted changes: %s", summarizeFileList(dirty))
	}
	return branch, nil
}

func commitPendingWorktreeChanges(sourceDir string, in IntegrateWorktreeInput) ([]string, string, error) {
	files, err := listPorcelainFiles(sourceDir)
	if err != nil {
		return nil, "", err
	}
	if len(files) > 0 {
		// Stage all worktree changes, then unstage any .jtao/ runtime directory if present.
		if _, err := runGit(sourceDir, "add", "-A"); err != nil {
			return nil, "", err
		}
		_, _ = runGit(sourceDir, "reset", "-q", "HEAD", "--", ".jtao")

		stagedOut, err := runGit(sourceDir, "diff", "--cached", "--name-only")
		if err != nil {
			return nil, "", err
		}
		if strings.TrimSpace(stagedOut) != "" {
			msg := strings.TrimSpace(in.CommitMessage)
			if msg == "" {
				msg = buildWorkItemCommitMessage(in.WorkItemID, in.Title)
			}
			args := buildCommitArgs(sourceDir, msg)
			if _, err := runGit(sourceDir, args...); err != nil {
				if isCommitMessageHookError(err) {
					fallbackMsg := buildFallbackCommitMessage(in.WorkItemID)
					if fallbackMsg != msg {
						fallbackArgs := buildCommitArgs(sourceDir, fallbackMsg)
						if _, fallbackErr := runGit(sourceDir, fallbackArgs...); fallbackErr == nil {
							head, hErr := runGit(sourceDir, "rev-parse", "HEAD")
							if hErr != nil {
								return nil, "", hErr
							}
							return files, head, nil
						} else {
							return nil, "", fmt.Errorf("%w (fallback commit %q also failed: %v)", err, fallbackMsg, fallbackErr)
						}
					}
				}
				return nil, "", err
			}
		}
	}

	head, err := runGit(sourceDir, "rev-parse", "HEAD")
	if err != nil {
		return nil, "", err
	}
	return files, head, nil
}

func buildCommitArgs(dir, message string) []string {
	var args []string
	if name, err := runGit(dir, "config", "--get", "user.name"); err != nil || strings.TrimSpace(name) == "" {
		args = append(args, "-c", "user.name=jtao")
	}
	if email, err := runGit(dir, "config", "--get", "user.email"); err != nil || strings.TrimSpace(email) == "" {
		args = append(args, "-c", "user.email=jtao@local")
	}
	args = append(args, "commit", "-m", message)
	return args
}

const (
	conventionalHeaderPrefix   = "chore(jtao): "
	conventionalFallbackPrefix = "chore: "
	conventionalMaxHeaderRunes = 72
)

func buildWorkItemCommitMessage(workItemID, title string) string {
	maxSubjectRunes := conventionalMaxHeaderRunes - len([]rune(conventionalHeaderPrefix))
	subject := sanitizeCommitSubject(title, workItemID, maxSubjectRunes)
	header := conventionalHeaderPrefix + subject
	if id := strings.TrimSpace(workItemID); id != "" {
		return fmt.Sprintf("%s\n\nWorkItem: %s", header, id)
	}
	return header
}

// sanitizeCommitSubject normalizes an arbitrary WorkItem title into a commitlint-friendly
// conventional commit subject: single-line, lowercase ASCII (avoiding sentence-case /
// start-case / pascal-case / upper-case failures), no trailing full stop, and bounded so
// the full header stays within 72 runes.
func sanitizeCommitSubject(title, workItemID string, maxRunes int) string {
	raw := strings.Join(strings.Fields(title), " ")
	if raw == "" {
		raw = strings.Join(strings.Fields(workItemID), " ")
	}
	if raw == "" {
		raw = "complete work item"
	}
	clean := strings.ToLower(raw)
	clean = trimCommitTrailingPunct(clean)
	if maxRunes > 0 {
		if runes := []rune(clean); len(runes) > maxRunes {
			clean = trimCommitTrailingPunct(strings.TrimSpace(string(runes[:maxRunes])))
		}
	}
	if clean == "" {
		return "complete work item"
	}
	return clean
}

func trimCommitTrailingPunct(s string) string {
	return strings.TrimSpace(strings.TrimRight(strings.TrimSpace(s), ".。!！?？;；:：,，"))
}

// buildFallbackCommitMessage builds a minimal scopeless, lowercase ASCII, bodyless
// conventional commit message used only when a repository's commit-msg/commitlint hook
// rejects the richer message (for example due to custom scope-enum or body rules).
func buildFallbackCommitMessage(workItemID string) string {
	maxSlugRunes := conventionalMaxHeaderRunes - len([]rune(conventionalFallbackPrefix))
	slug := toLowerASCIISlug(workItemID)
	if slug == "" {
		slug = "complete-work-item"
	}
	if len(slug) > maxSlugRunes {
		slug = strings.TrimRight(slug[:maxSlugRunes], "-")
	}
	if slug == "" {
		slug = "complete-work-item"
	}
	return conventionalFallbackPrefix + slug
}

func toLowerASCIISlug(raw string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// isCommitMessageHookError detects failures emitted by commitlint or commit-msg hooks
// so jtao can retry with a minimal conventional commit message without ever bypassing
// pre-commit / lint-staged code quality hooks.
func isCommitMessageHookError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, token := range []string{
		"commitlint",
		"commit-msg",
		"subject-case",
		"subject-empty",
		"subject-full-stop",
		"subject-max-length",
		"header-max-length",
		"header-full-stop",
		"header-case",
		"scope-enum",
		"scope-case",
		"scope-empty",
		"type-enum",
		"type-case",
		"type-empty",
		"body-leading-blank",
		"body-max-line-length",
		"footer-leading-blank",
		"footer-max-line-length",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func inspectPrimaryWorktree(primaryDir string) (branch, head string, dirtyFiles []string, err error) {
	branch, head, err = readPrimaryWorktreeHead(primaryDir)
	if err != nil {
		return "", "", nil, err
	}
	dirtyFiles, err = listPorcelainFiles(primaryDir)
	if err != nil {
		return "", "", nil, fmt.Errorf("inspect primary worktree status: %w", err)
	}
	return branch, head, dirtyFiles, nil
}

func readPrimaryWorktreeHead(primaryDir string) (branch, head string, err error) {
	branch, err = CurrentGitBranch(primaryDir)
	if err != nil || strings.TrimSpace(branch) == "" {
		return "", "", fmt.Errorf("primary worktree is detached or not on a branch; check out a branch before integrating")
	}
	head, err = runGit(primaryDir, "rev-parse", "HEAD")
	if err != nil {
		return "", "", fmt.Errorf("read primary HEAD: %w", err)
	}
	return branch, head, nil
}

func acquireIntegrationLock(ctx context.Context, lockDir, workItemID, worktreePath string, timeout time.Duration) (func(), error) {
	deadline := time.Now().Add(timeout)
	host, _ := os.Hostname()
	pid := os.Getpid()
	ownerIdentity, _, _ := ProcessIdentity(pid)
	owner := integrationLockOwner{
		PID:           pid,
		OwnerIdentity: ownerIdentity,
		Hostname:      host,
		WorkItemID:    workItemID,
		Worktree:      worktreePath,
		AcquiredAt:    time.Now().UTC().Format(time.RFC3339Nano),
	}

	for {
		if err := os.Mkdir(lockDir, 0o755); err == nil {
			if raw, mErr := json.MarshalIndent(owner, "", "  "); mErr == nil {
				_ = os.WriteFile(filepath.Join(lockDir, "owner.json"), append(raw, '\n'), 0o644)
			}
			return func() {
				_ = os.RemoveAll(lockDir)
			}, nil
		} else if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		// Best-effort cleanup must never take over a busy integration lock.
		if timeout == 0 {
			return nil, os.ErrExist
		}

		// Check whether an existing lock is stale before waiting.
		if isStaleIntegrationLock(lockDir, host) {
			_ = os.RemoveAll(lockDir)
			continue
		}

		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for lock %s", lockDir)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(defaultLockPollInterval):
		}
	}
}

func isStaleIntegrationLock(lockDir, localHost string) bool {
	ownerPath := filepath.Join(lockDir, "owner.json")
	raw, err := os.ReadFile(ownerPath)
	if err != nil {
		// Lock dir exists without owner.json: treat as stale only after stale age threshold.
		if info, statErr := os.Stat(lockDir); statErr == nil {
			return time.Since(info.ModTime()) > defaultStaleLockAge
		}
		return false
	}
	var owner integrationLockOwner
	if err := json.Unmarshal(raw, &owner); err != nil {
		if info, statErr := os.Stat(lockDir); statErr == nil {
			return time.Since(info.ModTime()) > defaultStaleLockAge
		}
		return false
	}
	if owner.Hostname == localHost && owner.PID > 0 && !IsProcessOwnerAlive(owner.PID, owner.OwnerIdentity) {
		return true
	}
	if acquiredAt, parseErr := time.Parse(time.RFC3339Nano, owner.AcquiredAt); parseErr == nil {
		return time.Since(acquiredAt) > defaultStaleLockAge
	}
	return false
}

func readCommitSubject(dir, sha string) string {
	if strings.TrimSpace(sha) == "" {
		return ""
	}
	subj, err := runGit(dir, "log", "-1", "--format=%s", sha)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(subj)
}

func shortSHA(sha string) string {
	trimmed := strings.TrimSpace(sha)
	if len(trimmed) > 8 {
		return trimmed[:8]
	}
	return trimmed
}

func summarizeFileList(files []string) string {
	if len(files) <= 3 {
		return strings.Join(files, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(files[:3], ", "), len(files)-3)
}

// IsRebaseInProgress reports whether dir currently has an unfinished git rebase.
func IsRebaseInProgress(dir string) bool {
	gitDir, err := runGit(dir, "rev-parse", "--git-dir")
	if err != nil || strings.TrimSpace(gitDir) == "" {
		return false
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}
	for _, marker := range []string{"rebase-merge", "rebase-apply"} {
		if _, statErr := os.Stat(filepath.Join(gitDir, marker)); statErr == nil {
			return true
		}
	}
	return false
}

func listConflictedFiles(dir string) []string {
	raw, err := runGitRaw(dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func parseConflictFilesFromOutput(raw string) []string {
	seen := make(map[string]struct{})
	var files []string
	normalized := strings.ReplaceAll(raw, "\r", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		const marker = "Merge conflict in "
		idx := strings.Index(line, marker)
		if idx < 0 {
			continue
		}
		file := strings.TrimRight(strings.TrimSpace(line[idx+len(marker):]), ").;")
		if file == "" {
			continue
		}
		if _, dup := seen[file]; dup {
			continue
		}
		seen[file] = struct{}{}
		files = append(files, file)
	}
	return files
}

// BranchCommit resolves a local release branch without checking it out.
func BranchCommit(dir, branch string) string {
	hash, err := runGit(dir, "show-ref", "--verify", "--hash", "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(hash)
}
