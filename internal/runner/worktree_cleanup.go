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

func (h WorktreeHandle) removed(reason string) WorktreeHandle {
	h.Path, h.WorkspacePath, h.Preserved = "", "", false
	h.CleanupReason = reason
	return h
}

// WorktreeCleanupOptions describes the terminal work item that owns a checkout.
// The caller must establish that the run and its workers have stopped before
// requesting Discard. A run status alone never authorizes forced removal.
type WorktreeCleanupOptions struct {
	Status        string
	DeliveryState string
	DeliveryRef   string
	Discard       bool
	AllowNoOutput bool
}

// Finalize only considers the checkout handed to it by the caller. The legacy
// preserveOnChange flag cannot bypass checks. Team can also release a clean
// checkout with no output.
func (m WorktreeManager) Finalize(workspaceRoot string, h WorktreeHandle, finalStatus string, _ bool, requireIntegration bool) (WorktreeHandle, error) {
	return m.FinalizeWithOptions(workspaceRoot, h, WorktreeCleanupOptions{
		Status: finalStatus, AllowNoOutput: !requireIntegration,
	})
}

// FinalizeWithOptions removes a delivered checkout or explicitly discards a
// cancelled or archived work item. All modes share the same ownership checks.
func (WorktreeManager) FinalizeWithOptions(workspaceRoot string, h WorktreeHandle, opts WorktreeCleanupOptions) (WorktreeHandle, error) {
	if !h.Enabled || h.Path == "" {
		return h, nil
	}
	status := strings.ToLower(strings.TrimSpace(opts.Status))
	var removalReason string
	switch {
	case opts.Discard:
		if status != "cancelled" && status != "archived" {
			return h.preserve("status-" + status), nil
		}
		removalReason = status
	case status != "done":
		return h.preserve("status-" + status), nil
	case h.IntegrationError != "":
		return h.preserve("not-integrated"), nil
	case opts.DeliveryState == "ready_for_release" && strings.TrimSpace(opts.DeliveryRef) != "":
		removalReason = "branch-released"
	case opts.DeliveryState != "" || opts.DeliveryRef != "":
		return h.preserve("not-integrated"), nil
	case h.Integrated:
		removalReason = "integrated"
	case opts.AllowNoOutput && h.IntegrationNodeID == "" && h.IntegratedCommit == "":
		removalReason = "no-output"
	default:
		return h.preserve("not-integrated"), nil
	}
	if !filepath.IsAbs(h.Path) || filepath.Clean(h.Path) != h.Path || filepath.Dir(h.Path) != h.WorkspacePath ||
		strings.TrimSpace(h.OwnerRunID) == "" || h.InitialHead == "" ||
		!strings.HasPrefix(filepath.Base(h.WorkspacePath), "jtao-wt-"+sanitizeDirToken(h.OwnerRunID)+"-") {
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
		return h.removed(removalReason), nil
	}
	primary, err := ResolvePrimaryWorktree(workspaceRoot)
	if err != nil {
		return h.preserve("primary-check-failed"), err
	}
	gitDir, reason, err := h.checkRegistration(common, workspaceRoot, primary, opts.Discard)
	if reason != "" {
		return h.preserve(reason), err
	}
	args := []string{"worktree", "remove"}
	removeParent := os.Remove
	if opts.Discard {
		if reason, err := checkWorktreeActivity(gitDir, ""); reason != "" {
			return h.preserve(reason), err
		}
		args = append(args, "--force")
		removeParent = os.RemoveAll
	} else if reason, err := h.checkDelivery(primary, gitDir, opts.DeliveryRef); reason != "" {
		return h.preserve(reason), err
	}

	// Never delete the workspace behind Git's back if it refuses removal.
	if _, err := runGit(primary, append(args, "--", h.Path)...); err != nil {
		return h.preserve("remove-failed"), err
	}
	if err := removeParent(h.WorkspacePath); err != nil && !os.IsNotExist(err) {
		h.Path = ""
		return h.preserve("parent-remove-failed"), err
	}
	if opts.Discard {
		_, _ = runGit(primary, "worktree", "prune")
	}
	return h.removed(removalReason), nil
}

func (h WorktreeHandle) checkDelivery(primary, gitDir, deliveryRef string) (string, error) {
	head, err := runGit(h.Path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "head-check-failed", err
	}
	if deliveryRef == "" {
		if reason, err := h.checkIntegration(primary, head); reason != "" {
			return reason, err
		}
	}
	if reason, err := checkWorktreeFiles(h.Path); reason != "" {
		return reason, err
	}
	if deliveryRef != "" {
		// A symbolic HEAD stays unchanged when the branch tip moves.
		ref := "refs/heads/" + deliveryRef
		tip, err := runGit(primary, "show-ref", "--verify", "--hash", ref)
		if err != nil || tip != head {
			return "delivery-ref-mismatch", err
		}
		return checkWorktreeActivity(gitDir, "ref: "+ref)
	}
	return checkWorktreeActivity(gitDir, head)
}

func (h WorktreeHandle) checkIntegration(primary, head string) (string, error) {
	branch, target, err := readPrimaryWorktreeHead(primary)
	if err != nil {
		return "primary-check-failed", err
	}
	if h.IntegratedBranch != "" && h.IntegratedBranch != branch {
		return "primary-branch-changed", nil
	}
	if !h.Integrated && head != h.InitialHead {
		return "not-integrated", nil
	}
	if !worktreeHistoryIntegrated(primary, head, target) {
		return "unique-commits", nil
	}
	if h.IntegratedCommit != "" && h.IntegratedCommit != head && !IsCommitOnHead(primary, h.IntegratedCommit) {
		return "not-integrated", nil
	}
	return "", nil
}

func (h WorktreeHandle) checkRegistration(common, workspaceRoot, primary string, discard bool) (string, string, error) {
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
	if !discard {
		entries, err := os.ReadDir(h.WorkspacePath)
		if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(h.Path) {
			return "", "local-workspace-files", err
		}
	}
	parent, err := filepath.EvalSymlinks(h.WorkspacePath)
	if err != nil {
		return "", "invalid-worktree", err
	}
	// Git locates a worktree for removal by its registration's back-pointer.
	// Require it to point back at the exact checkout whose marker we verified.
	raw, err := os.ReadFile(filepath.Join(gitDir, "gitdir"))
	if err != nil {
		return "", "registration-check-failed", err
	}
	link := strings.TrimSpace(string(raw))
	if !filepath.IsAbs(link) {
		link = filepath.Join(gitDir, link)
	}
	if registered, err := filepath.EvalSymlinks(link); err != nil || registered != filepath.Join(parent, filepath.Base(h.Path), ".git") {
		return "", "unowned-worktree", nil
	}
	for _, dir := range []string{workspaceRoot, primary, common, "."} {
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
	// Only explicit discard is independent of the checkout's HEAD. For a
	// delivery, even a switch to another branch at the same SHA is unsafe.
	if expectedHead == "" {
		return "", nil
	}
	head, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil || strings.TrimSpace(string(head)) != expectedHead {
		return "active-worktree", err
	}
	return "", nil
}

func checkWorktreeFiles(dir string) (string, error) {
	// Git removes ignored files too. Only allow known caches and runtime
	// markers, and check tracked paths even under .jtao/ or a cache directory.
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
		if isIgnoredCache(path) {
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
		// Clean tracked databases and their SQLite sidecars do not appear in status.
		if path, ok := strings.CutPrefix(entry, "H .jtao/workflow/"); ok &&
			(strings.HasSuffix(path, ".db") || strings.Contains(path, ".db-")) {
			return "workflow-database", nil
		}
	}
	return "", nil
}

func isRuntimeMarker(path string) bool {
	return path == ".jtao/runtime.txt" || path == ".jtao/verified"
}

func isIgnoredCache(path string) bool {
	// --ignored=matching can report either a whole directory or individual
	// entries (e.g. dist/*). Match directory components, never name prefixes.
	for {
		name, rest, dir := strings.Cut(path, "/")
		if !dir {
			return name == ".eslintcache" || name == ".stylelintcache" || strings.HasSuffix(name, ".tsbuildinfo")
		}
		switch name {
		case ".jtao":
			return false
		case "node_modules", ".astro", ".generated", "__pycache__", ".nlab",
			"dist", "build", "target", "coverage", ".cache", ".next", ".nuxt",
			".turbo", ".vite", ".pytest_cache", ".mypy_cache", ".ruff_cache":
			return true
		}
		path = rest
	}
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
