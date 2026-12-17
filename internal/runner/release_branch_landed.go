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

type DefaultTargetRefs struct {
	Branch string
	SHA    string
}

// ResolveDefaultTargetRefs only reads local refs. Remote reconciliation may
// supply a newer SHA even when the tracking ref has not been written.
func ResolveDefaultTargetRefs(dir string) DefaultTargetRefs {
	const prefix = "refs/remotes/origin/"
	ref, _ := runGit(dir, "symbolic-ref", "-q", prefix+"HEAD")
	branches := []string{"main", "master"}
	if strings.HasPrefix(ref, prefix) {
		branches = []string{strings.TrimPrefix(ref, prefix)}
	}
	for _, b := range branches {
		if sha, err := runGit(dir, "rev-parse", "--verify", "--quiet", prefix+b+"^{commit}"); err == nil {
			return DefaultTargetRefs{b, sha}
		}
	}
	if len(branches) > 1 && BranchCommit(dir, "main") == "" && BranchCommit(dir, "master") != "" {
		return DefaultTargetRefs{Branch: "master"}
	}
	return DefaultTargetRefs{Branch: branches[0]}
}

type landingKey struct{ dir, id, head, target string }

var landingCache sync.Map

func IsReleaseBranchLanded(dir, branch, head, initialHead, id string, target DefaultTargetRefs) bool {
	if head == "" && branch != "" {
		head = BranchCommit(dir, branch)
	}
	return head != "" && target.SHA != "" && unlandedCount(dir, head, initialHead, id, target.SHA) == 0
}

func AheadOfDefaultCount(dir, branch string, target DefaultTargetRefs) int {
	if branch == "" || branch == target.Branch || target.SHA == "" {
		return 0
	}
	head := BranchCommit(dir, branch)
	if head == "" {
		return 0
	}
	return max(0, unlandedCount(dir, head, "", "", target.SHA))
}

// A negative result denotes an inconclusive Git operation. Never cache it
// or treat it as permission to retire a branch.
func unlandedCount(dir, head, initial, id, target string) int {
	key := landingKey{dir, id, head, target}
	if v, ok := landingCache.Load(key); ok {
		return v.(int)
	}
	count := inspectLanding(dir, head, initial, id, target)
	if count >= 0 {
		landingCache.Store(key, count)
	}
	return count
}

func inspectLanding(dir, head, initial, id, target string) int {
	if !isHexCommitSHA(head) || !isHexCommitSHA(target) {
		return -1
	}
	if yes, err := gitCommitIsAncestor(dir, head, target); err != nil {
		return -1
	} else if yes {
		return 0
	}
	base, err := runGit(dir, "merge-base", head, target)
	if err != nil {
		return -1
	}
	limit := base
	if isHexCommitSHA(initial) && initial != head {
		if ok, _ := gitCommitIsAncestor(dir, initial, head); ok {
			limit = initial
		}
	}
	cherry, err := runGit(dir, "cherry", target, head, limit)
	if err != nil {
		return -1
	}
	pending := make(map[string]bool)
	for line := range strings.SplitSeq(cherry, "\n") {
		if sha, ok := strings.CutPrefix(line, "+ "); ok {
			pending[sha] = true
		}
	}
	if len(pending) == 0 {
		if strings.HasPrefix(cherry, "- ") {
			return 0
		}
		// cherry ignores merge commits.
		pending[head] = true
	}
	if diff, err := runGit(dir, "diff", "--name-only", limit, head, "--"); err == nil && diff != "" {
		if tree, err := runGit(dir, "merge-tree", "--write-tree", target, head); err == nil {
			if want, err := runGit(dir, "rev-parse", target+"^{tree}"); err == nil && tree == want {
				return 0
			}
		}
	}
	if id != "" {
		if landedTrailer(dir, base, target, id) {
			return 0
		}
		return len(pending)
	}
	// A continuous branch can contain several independently resolved items.
	count := len(pending)
	// Read local trailers in one walk rather than spawning Git for every commit.
	log, err := runGit(dir, "log", "--format=%H%x00%(trailers:key=WorkItem,valueonly,separator=%x00)", target+".."+head, "--")
	if err != nil {
		return -1
	}
	for line := range strings.SplitSeq(log, "\n") {
		sha, itemID, ok := strings.Cut(line, "\x00")
		if ok && pending[sha] && itemID != "" && !strings.ContainsRune(itemID, 0) && landedTrailer(dir, base, target, itemID) {
			count--
		}
	}
	return count
}

func landedTrailer(dir, base, target, id string) bool {
	line := "WorkItem: " + id
	out, err := runGitRaw(dir, "log", "--fixed-strings", "--grep="+line, "--format=%(trailers:only)", base+".."+target, "--")
	if err == nil {
		for s := range strings.SplitSeq(out, "\n") {
			if s == line {
				return true
			}
		}
	}
	return false
}

func protectedBranch(branch string) bool { return branch == "main" || branch == "master" }

func cutPublishBranch(dir, start string) (string, error) {
	prefix := "jtao/publish-" + time.Now().Format("20060102")
	name := prefix
	for i := 2; BranchCommit(dir, name) != ""; i++ {
		name = fmt.Sprintf("%s-%d", prefix, i)
	}
	_, err := runGit(dir, "switch", "--no-track", "-c", name, start)
	return name, err
}

func PreparePublishBranch(ctx context.Context, workspace string) error {
	dir, err := ResolvePrimaryWorktree(workspace)
	if err != nil {
		return err
	}
	target := ResolveDefaultTargetRefs(dir)
	env := append(BuildAugmentedEnv(os.Environ(), ""), "GIT_TERMINAL_PROMPT=0")
	ExecProcessGroup(ctx, "git", []string{"fetch", "--no-tags", "origin", fetchRemoteBranchRefspec("origin", target.Branch)}, dir, env, 5*time.Second)
	common, err := ResolveGitCommonDir(dir)
	if err != nil {
		return err
	}
	unlock, err := acquireIntegrationLock(ctx, filepath.Join(common, DefaultIntegrationLockName), "prepare-publish", workspace, defaultLockWaitTimeout)
	if err != nil {
		return err
	}
	defer unlock()
	target = ResolveDefaultTargetRefs(dir)
	branch, head, dirty, err := inspectPrimaryWorktree(dir)
	if err != nil || len(dirty) > 0 || target.SHA == "" || IsRebaseInProgress(dir) {
		return nil
	}
	if protectedBranch(branch) || branch == target.Branch {
		_, _ = runGit(dir, "merge", "--ff-only", "--no-autostash", target.SHA)
		return nil
	}
	if IsReleaseBranchLanded(dir, branch, head, "", "", target) {
		_, err = cutPublishBranch(dir, target.SHA)
		return err
	}
	if _, err = runGit(dir, "rebase", "--no-autostash", "--no-update-refs", target.SHA); err != nil && IsRebaseInProgress(dir) {
		_, err = runGit(dir, "rebase", "--abort")
		return err
	}
	return nil
}
