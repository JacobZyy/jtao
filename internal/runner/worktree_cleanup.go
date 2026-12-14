package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

func (h WorktreeHandle) ownerMarker(gitDir string) string {
	return filepath.Join(gitDir, "jtao-owner-"+hashText(h.OwnerRunID+"\x00"+h.Path+"\x00"+h.InitialHead))
}

func (h WorktreeHandle) preserve(reason string) WorktreeHandle {
	h.Preserved, h.CleanupReason = true, reason
	return h
}

func (h WorktreeHandle) removed() WorktreeHandle {
	h.Path, h.WorkspacePath, h.Preserved = "", "", false
	h.CleanupReason = "no-output"
	if h.Integrated {
		h.CleanupReason = "integrated"
	}
	return h
}

// Finalize only considers the checkout handed to it by the caller. The legacy
// preserveOnChange flag can no longer bypass checks. Solo requires a completed
// integration gate. Team can also release a clean checkout with no output.
func (WorktreeManager) Finalize(workspaceRoot string, h WorktreeHandle, finalStatus string, _ bool, requireIntegration bool) (WorktreeHandle, error) {
	if !h.Enabled || h.Path == "" {
		return h, nil
	}
	if status := strings.ToLower(strings.TrimSpace(finalStatus)); status != "done" {
		return h.preserve("status-" + status), nil
	}
	if h.IntegrationError != "" || (!h.Integrated && (requireIntegration || h.IntegrationNodeID != "" || h.IntegratedCommit != "")) {
		return h.preserve("not-integrated"), nil
	}
	if !filepath.IsAbs(h.Path) || filepath.Clean(h.Path) != h.Path || filepath.Dir(h.Path) != h.WorkspacePath ||
		!strings.HasPrefix(filepath.Base(h.WorkspacePath), "jtao-wt-"+sanitizeDirToken(h.OwnerRunID)+"-") || h.InitialHead == "" {
		return h.preserve("unowned-worktree"), nil
	}

	common, err := ResolveGitCommonDir(workspaceRoot)
	if err != nil {
		return h.preserve("repository-check-failed"), err
	}
	release, err := acquireIntegrationLock(context.Background(), filepath.Join(common, DefaultIntegrationLockName), h.OwnerRunID, h.Path, 0)
	if errors.Is(err, os.ErrExist) {
		return h.preserve("integration-locked"), nil
	}
	if err != nil {
		return h.preserve("lock-failed"), err
	}
	defer release()

	if _, err := os.Lstat(h.WorkspacePath); os.IsNotExist(err) {
		// A previous call may have finished before the cleared handle was persisted.
		return h.removed(), nil
	}
	gitDir, reason, err := h.checkRegistration(common, workspaceRoot)
	if reason != "" {
		return h.preserve(reason), err
	}
	primary, err := ResolvePrimaryWorktree(workspaceRoot)
	if err != nil {
		return h.preserve("primary-check-failed"), err
	}
	branch, target, err := readPrimaryWorktreeHead(primary)
	if err != nil {
		return h.preserve("primary-check-failed"), err
	}
	if h.IntegratedBranch != "" && h.IntegratedBranch != branch {
		return h.preserve("primary-branch-changed"), nil
	}
	head, err := runGit(h.Path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return h.preserve("head-check-failed"), err
	}
	if !h.Integrated && head != h.InitialHead {
		return h.preserve("not-integrated"), nil
	}
	if !worktreeHistoryIntegrated(primary, head, target) {
		return h.preserve("unique-commits"), nil
	}
	if h.IntegratedCommit != "" && h.IntegratedCommit != head && !IsCommitOnHead(primary, h.IntegratedCommit) {
		return h.preserve("not-integrated"), nil
	}
	if reason, err := checkWorktreeFiles(h.Path); reason != "" {
		return h.preserve(reason), err
	}
	if reason, err := checkWorktreeActivity(gitDir, head); reason != "" {
		return h.preserve(reason), err
	}

	// Git makes the final decision, including any late lock or untracked
	// files. Never fall back to deleting the checkout behind Git's back.
	if _, err := runGit(primary, "worktree", "remove", "--", h.Path); err != nil {
		return h.preserve("remove-failed"), err
	}
	if err := os.Remove(h.WorkspacePath); err != nil && !os.IsNotExist(err) {
		h.Path = ""
		return h.preserve("parent-remove-failed"), err
	}
	return h.removed(), nil
}

func (h WorktreeHandle) checkRegistration(common, workspaceRoot string) (string, string, error) {
	for _, path := range []string{h.WorkspacePath, h.Path} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			return "", "invalid-worktree", err
		}
	}
	if !IsLinkedWorktree(h.Path) {
		return "", "not-linked-worktree", nil
	}
	gitDir, err := runGit(h.Path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", "registration-check-failed", err
	}
	if filepath.Dir(gitDir) != filepath.Join(common, "worktrees") {
		return "", "foreign-worktree", nil
	}
	marker, err := os.Lstat(h.ownerMarker(gitDir))
	if err != nil || !marker.IsDir() {
		return "", "unowned-worktree", nil
	}
	entries, err := os.ReadDir(h.WorkspacePath)
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(h.Path) {
		return "", "local-workspace-files", err
	}
	parent, err := filepath.EvalSymlinks(h.WorkspacePath)
	if err != nil {
		return "", "invalid-worktree", err
	}
	for _, dir := range []string{workspaceRoot, "."} {
		current, err := filepath.Abs(dir)
		if err == nil {
			current, err = filepath.EvalSymlinks(current)
		}
		if err != nil {
			return "", "activity-check-failed", err
		}
		if rel, err := filepath.Rel(parent, current); err == nil && filepath.IsLocal(rel) {
			return "", "active-worktree", nil
		}
	}
	return gitDir, "", nil
}

func checkWorktreeActivity(gitDir, expectedHead string) (string, error) {
	for _, name := range []string{"locked", "index.lock", "HEAD.lock", "rebase-apply", "rebase-merge", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "sequencer", "BISECT_START"} {
		if _, err := os.Lstat(filepath.Join(gitDir, name)); !os.IsNotExist(err) {
			if name == "locked" {
				return "worktree-locked", err
			}
			return "git-operation-in-progress", err
		}
	}
	// Require the same detached SHA we checked, even if a branch was
	// checked out at that exact commit while we were checking history.
	head, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil || strings.TrimSpace(string(head)) != expectedHead {
		return "active-worktree", err
	}
	return "", nil
}

func checkWorktreeFiles(dir string) (string, error) {
	// Git will remove ignored files too. Only discard generated dependencies
	// and ignored JTAO runtime state. Check tracked paths even under .jtao/.
	raw, err := runGitRaw(dir, "--no-optional-locks", "status", "--porcelain=v1", "-z",
		"--no-renames", "--untracked-files=normal", "--ignored=matching", "--ignore-submodules=none")
	if err != nil {
		return "detect-changes-error", err
	}
	for entry := range strings.SplitSeq(raw, "\x00") {
		if entry == "" {
			continue
		}
		path, ignored := strings.CutPrefix(entry, "!! ")
		if !ignored {
			return "changes-detected", nil
		}
		if strings.HasSuffix("/"+path, "/node_modules/") {
			continue
		}
		// Git collapses an ignored .jtao/ into one entry. It can contain
		// another workflow DB or local setup, not just runtime markers.
		if path == ".jtao/" {
			entries, err := os.ReadDir(filepath.Join(dir, ".jtao"))
			if err != nil {
				return "detect-changes-error", err
			}
			for _, e := range entries {
				if !e.Type().IsRegular() || !isRuntimeMarker(path+e.Name()) {
					return "ignored-local-files", nil
				}
			}
		} else if !isRuntimeMarker(path) {
			return "ignored-local-files", nil
		}
	}
	// Both status and worktree remove can silently skip tracked user
	// changes under assume-unchanged (lowercase) or skip-worktree (S).
	index, err := runGitRaw(dir, "ls-files", "-v", "-z")
	if err != nil {
		return "detect-changes-error", err
	}
	for entry := range strings.SplitSeq(index, "\x00") {
		if entry != "" && !strings.HasPrefix(entry, "H ") {
			return "hidden-index-changes", nil
		}
	}
	return "", nil
}

func isRuntimeMarker(path string) bool {
	return path == ".jtao/runtime.txt" || path == ".jtao/verified"
}

// A rebase can rewrite every SHA. Never infer containment of a whole range
// from patch equivalence of its tip. Git cherry also skips merge commits.
func worktreeHistoryIntegrated(dir, head, target string) bool {
	ancestor, err := gitCommitIsAncestor(dir, head, target)
	if err != nil || ancestor {
		return ancestor
	}
	base, err := worktreeMergeBase(dir, head, target)
	if err != nil || base == "" {
		return false
	}
	merges, err := runGit(dir, "rev-list", "--merges", "--max-count=1", base+".."+head)
	return err == nil && merges == "" && allLocalCommitsContainedInRef(dir, base, head, target)
}
