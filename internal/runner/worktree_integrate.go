package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// IntegrateWorktreeResult reports the exact outcome of S5 commit & rebase integration.
type IntegrateWorktreeResult struct {
	Status            string   `json:"status"` // integrated | noop | blocked | conflict
	CommitSHA         string   `json:"commitSha,omitempty"`
	CommitMessage     string   `json:"commitMessage,omitempty"`
	PrimaryBranch     string   `json:"primaryBranch,omitempty"`
	PrimaryHeadBefore string   `json:"primaryHeadBefore,omitempty"`
	PrimaryHeadAfter  string   `json:"primaryHeadAfter,omitempty"`
	CommittedFiles    []string `json:"committedFiles,omitempty"`
	ConflictFiles     []string `json:"conflictFiles,omitempty"`
	Reason            string   `json:"reason,omitempty"`
}

// PushWorktreeResult reports the outcome of pushing a repository's primary worktree branch.
type PushWorktreeResult struct {
	PrimaryWorktree string `json:"primaryWorktree"`
	Branch          string `json:"branch"`
	Remote          string `json:"remote,omitempty"`
	AlreadyUpToDate bool   `json:"alreadyUpToDate"`
	Output          string `json:"output,omitempty"`
}

// PrimaryGitSync describes the local push/sync status of a repository's primary worktree
// using only local Git refs (zero network I/O).
type PrimaryGitSync struct {
	PrimaryWorktree string
	Branch          string
	RemoteRef       string
	HasRemote       bool
	AheadCount      int
}

// InspectPrimaryGitSync inspects the primary worktree's branch and local remote-tracking ref
// to determine whether commits are pending push without making any network calls.
func InspectPrimaryGitSync(workspacePath string) PrimaryGitSync {
	primaryDir, err := ResolvePrimaryWorktree(workspacePath)
	if err != nil {
		return PrimaryGitSync{}
	}
	branch, err := runGit(primaryDir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || strings.TrimSpace(branch) == "" {
		return PrimaryGitSync{PrimaryWorktree: primaryDir}
	}

	sync := PrimaryGitSync{
		PrimaryWorktree: primaryDir,
		Branch:          branch,
	}

	if upstream, uErr := runGit(primaryDir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"); uErr == nil && strings.TrimSpace(upstream) != "" {
		sync.RemoteRef = strings.TrimSpace(upstream)
		sync.HasRemote = true
	} else {
		originRef := "refs/remotes/origin/" + branch
		if _, vErr := runGit(primaryDir, "rev-parse", "--verify", "--quiet", originRef); vErr == nil {
			sync.RemoteRef = originRef
			sync.HasRemote = true
		} else if _, rErr := runGit(primaryDir, "remote", "get-url", "origin"); rErr == nil {
			sync.HasRemote = true
		}
	}

	if sync.RemoteRef != "" {
		if countOut, cErr := runGit(primaryDir, "rev-list", "--count", sync.RemoteRef+"..HEAD"); cErr == nil {
			var count int
			if _, scanErr := fmt.Sscanf(strings.TrimSpace(countOut), "%d", &count); scanErr == nil && count >= 0 {
				sync.AheadCount = count
			}
		}
	} else if sync.HasRemote {
		if countOut, cErr := runGit(primaryDir, "rev-list", "--count", "HEAD"); cErr == nil {
			var count int
			if _, scanErr := fmt.Sscanf(strings.TrimSpace(countOut), "%d", &count); scanErr == nil && count >= 0 {
				sync.AheadCount = count
			}
		}
	}

	return sync
}

// IsCommitPushed reports whether commitSHA is already contained in remoteRef locally.
func IsCommitPushed(primaryDir, commitSHA, remoteRef string) bool {
	if strings.TrimSpace(primaryDir) == "" || strings.TrimSpace(commitSHA) == "" || strings.TrimSpace(remoteRef) == "" {
		return false
	}
	_, err := runGit(primaryDir, "merge-base", "--is-ancestor", commitSHA, remoteRef)
	return err == nil
}

// IsCommitOnHead reports whether commitSHA is reachable from the primary worktree's current HEAD.
func IsCommitOnHead(primaryDir, commitSHA string) bool {
	if strings.TrimSpace(primaryDir) == "" || strings.TrimSpace(commitSHA) == "" {
		return false
	}
	_, err := runGit(primaryDir, "merge-base", "--is-ancestor", commitSHA, "HEAD")
	return err == nil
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

// PushPrimaryWorktree runs `git push` from the repository's primary (main) worktree
// on its currently checked-out branch. When no upstream is configured yet, it uses
// `git push -u origin <branch>` if an `origin` remote exists.
func PushPrimaryWorktree(ctx context.Context, workspacePath string) (PushWorktreeResult, error) {
	primaryDir, err := ResolvePrimaryWorktree(workspacePath)
	if err != nil {
		return PushWorktreeResult{}, err
	}

	branch, err := runGit(primaryDir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || strings.TrimSpace(branch) == "" {
		return PushWorktreeResult{}, fmt.Errorf("primary worktree %s is on a detached HEAD; checkout a branch before pushing", primaryDir)
	}

	var pushArgs []string
	remote := ""
	if upstream, uErr := runGit(primaryDir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}"); uErr == nil && strings.TrimSpace(upstream) != "" {
		pushArgs = []string{"push"}
		if slash := strings.IndexByte(upstream, '/'); slash > 0 {
			remote = upstream[:slash]
		}
	} else {
		if _, rErr := runGit(primaryDir, "remote", "get-url", "origin"); rErr != nil {
			return PushWorktreeResult{}, fmt.Errorf("branch %s has no upstream tracking branch and no origin remote is configured", branch)
		}
		remote = "origin"
		pushArgs = []string{"push", "-u", "origin", branch}
	}

	env := BuildAugmentedEnv(os.Environ(), "")
	proc := ExecProcessGroup(ctx, "git", pushArgs, primaryDir, env, 60*time.Second)
	combined := strings.TrimSpace(strings.TrimSpace(proc.Stdout) + "\n" + strings.TrimSpace(proc.Stderr))
	if proc.StartFailed || proc.TimedOut || proc.Aborted || proc.ExitCode != 0 {
		detail := combined
		if detail == "" && proc.Err != nil {
			detail = proc.Err.Error()
		}
		return PushWorktreeResult{}, fmt.Errorf("git %s failed in %s: %s", strings.Join(pushArgs, " "), primaryDir, detail)
	}

	upToDate := strings.Contains(strings.ToLower(combined), "everything up-to-date")
	return PushWorktreeResult{
		PrimaryWorktree: primaryDir,
		Branch:          branch,
		Remote:          remote,
		AlreadyUpToDate: upToDate,
		Output:          combined,
	}, nil
}

type integrationLockOwner struct {
	PID        int    `json:"pid"`
	Hostname   string `json:"hostname"`
	WorkItemID string `json:"workItemId"`
	Worktree   string `json:"worktree"`
	AcquiredAt string `json:"acquiredAt"`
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
	branch, err = runGit(primaryDir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || strings.TrimSpace(branch) == "" {
		return "", "", nil, fmt.Errorf("primary worktree is detached or not on a branch; check out a branch before integrating")
	}
	head, err = runGit(primaryDir, "rev-parse", "HEAD")
	if err != nil {
		return "", "", nil, fmt.Errorf("read primary HEAD: %w", err)
	}
	dirtyFiles, err = listPorcelainFiles(primaryDir)
	if err != nil {
		return "", "", nil, fmt.Errorf("inspect primary worktree status: %w", err)
	}
	return branch, head, dirtyFiles, nil
}

func acquireIntegrationLock(ctx context.Context, lockDir, workItemID, worktreePath string, timeout time.Duration) (func(), error) {
	deadline := time.Now().Add(timeout)
	host, _ := os.Hostname()
	owner := integrationLockOwner{
		PID:        os.Getpid(),
		Hostname:   host,
		WorkItemID: workItemID,
		Worktree:   worktreePath,
		AcquiredAt: time.Now().UTC().Format(time.RFC3339Nano),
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
	if owner.Hostname == localHost && owner.PID > 0 && !isLocalPIDAlive(owner.PID) {
		return true
	}
	if acquiredAt, parseErr := time.Parse(time.RFC3339Nano, owner.AcquiredAt); parseErr == nil {
		return time.Since(acquiredAt) > defaultStaleLockAge
	}
	return false
}

func isLocalPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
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

// StartRebaseForResolution starts `git rebase --onto ontoCommit baseCommit sourceHead`
// inside the isolated worktree without aborting on conflict so an agent can resolve markers.
// Returns (resolvedCleanly, conflictFiles, err).
func StartRebaseForResolution(sourceDir, ontoCommit, baseCommit, sourceHead string) (bool, []string, error) {
	if strings.TrimSpace(sourceDir) == "" || strings.TrimSpace(ontoCommit) == "" || strings.TrimSpace(sourceHead) == "" {
		return false, nil, fmt.Errorf("sourceDir, ontoCommit, and sourceHead are required")
	}
	if strings.TrimSpace(baseCommit) == "" {
		baseCommit = sourceHead
	}
	// Clean any stale rebase state before starting.
	if IsRebaseInProgress(sourceDir) {
		_, _ = runGit(sourceDir, "rebase", "--abort")
	}
	out, err := runGit(sourceDir, "rebase", "--onto", ontoCommit, baseCommit, sourceHead)
	if err == nil {
		return true, nil, nil
	}
	files := listConflictedFiles(sourceDir)
	if len(files) == 0 {
		files = parseConflictFilesFromOutput(out + "\n" + err.Error())
	}
	if !IsRebaseInProgress(sourceDir) && len(files) == 0 {
		return false, nil, err
	}
	return false, files, nil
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

// VerifyRebaseResolved verifies that no rebase is still in progress, the isolated worktree
// has no uncommitted/unmerged files, and ontoCommit is an ancestor of the new HEAD.
func VerifyRebaseResolved(sourceDir, ontoCommit string) (string, error) {
	if IsRebaseInProgress(sourceDir) {
		return "", fmt.Errorf("git rebase is still in progress in %s", sourceDir)
	}
	if unmerged := listConflictedFiles(sourceDir); len(unmerged) > 0 {
		return "", fmt.Errorf("unmerged conflict files remain: %s", summarizeFileList(unmerged))
	}
	dirty, err := listPorcelainFiles(sourceDir)
	if err != nil {
		return "", fmt.Errorf("inspect worktree status after conflict resolution: %w", err)
	}
	if len(dirty) > 0 {
		return "", fmt.Errorf("worktree still has uncommitted files after conflict resolution: %s", summarizeFileList(dirty))
	}
	newHead, err := runGit(sourceDir, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(newHead) == "" {
		return "", fmt.Errorf("read resolved worktree HEAD: %w", err)
	}
	if strings.TrimSpace(ontoCommit) != "" {
		if _, ancErr := runGit(sourceDir, "merge-base", "--is-ancestor", ontoCommit, newHead); ancErr != nil {
			return "", fmt.Errorf("resolved HEAD %s does not descend from primary HEAD %s", shortSHA(newHead), shortSHA(ontoCommit))
		}
	}
	return newHead, nil
}

// AbortAndResetWorktree aborts any active rebase and restores the isolated worktree
// cleanly back to resetHead so no broken conflict markers remain.
func AbortAndResetWorktree(sourceDir, resetHead string) error {
	if IsRebaseInProgress(sourceDir) {
		_, _ = runGit(sourceDir, "rebase", "--abort")
	}
	if strings.TrimSpace(resetHead) != "" {
		if _, err := runGit(sourceDir, "checkout", "--detach", "--force", resetHead); err != nil {
			return err
		}
		_, _ = runGit(sourceDir, "reset", "--hard", resetHead)
	}
	return nil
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
