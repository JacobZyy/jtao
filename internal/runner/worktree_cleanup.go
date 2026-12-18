package runner

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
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
	if !h.Integrated && head != h.InitialHead {
		return "not-integrated", nil
	}
	if !worktreeHistoryIntegrated(primary, head, target) {
		if h.IntegratedBranch == "" || h.IntegratedBranch == branch {
			return "unique-commits", nil
		}
		tip, err := runGit(primary, "show-ref", "--verify", "--hash", "refs/heads/"+h.IntegratedBranch)
		if err != nil || !worktreeHistoryIntegrated(primary, head, tip) {
			return "primary-branch-changed", nil
		}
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
	cfg := loadWorktreeConfig()
	primary := ""
	if IsLinkedWorktree(dir) {
		primary, _ = ResolvePrimaryWorktree(dir)
	}
	for entry := range strings.SplitSeq(raw, "\x00") {
		if entry == "" {
			continue
		}
		path, ignored := strings.CutPrefix(entry, "!! ")
		if !ignored {
			return "changes-detected", nil
		}
		if _, ok := cacheDirectory(dir, path, cfg.ExtraCleanupCaches); ok {
			if !safeCacheTree(filepath.Join(dir, path)) {
				return "ignored-local-files", nil
			}
			continue
		}
		if !safeIgnoredFile(dir, primary, path) {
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

func safeIgnoredFile(dir, primary, path string) bool {
	if isRuntimeMarker(path) {
		return true
	}
	name := filepath.Base(path)
	if path == ".jtao/" {
		entries, err := os.ReadDir(filepath.Join(dir, path))
		if err != nil {
			return false
		}
		for _, e := range entries {
			if e.IsDir() && e.Name() == "workflow" && primary != "" && emptyWorkflow(dir) {
				continue
			}
			if !e.Type().IsRegular() || !isRuntimeMarker(path+e.Name()) {
				return false
			}
		}
		return true
	}
	if strings.HasPrefix(path, ".jtao/workflow/") {
		return primary != "" && emptyWorkflow(dir)
	}
	if strings.HasPrefix(path, ".jtao/") {
		return false
	}
	if name == ".eslintcache" || name == ".stylelintcache" || strings.HasSuffix(name, ".tsbuildinfo") {
		info, err := os.Lstat(filepath.Join(dir, path))
		return err == nil && info.Mode().IsRegular()
	}
	if primary == "" {
		return false
	}
	if path == ".env.local" || path == ".worktreeinclude" {
		return identicalFiles(dir, primary, path)
	}
	patterns, err := regularContents(filepath.Join(primary, ".worktreeinclude"))
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(patterns), "\n") {
		pattern := strings.TrimSpace(line)
		if pattern == "" || strings.HasPrefix(pattern, "#") || strings.HasPrefix(pattern, "!") {
			continue
		}
		if match, _ := filepath.Match(pattern, path); match {
			return identicalFiles(dir, primary, path)
		}
	}
	return false
}

// Check every table, including tables introduced by later schema versions.
// Read through SQLite so committed WAL rows are visible.
func emptyWorkflow(dir string) bool {
	root := filepath.Join(dir, ".jtao", "workflow")
	entries, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	files := 0
	for _, e := range entries {
		if e.IsDir() && e.Name() == "receipts" {
			receipts, err := os.ReadDir(filepath.Join(root, e.Name()))
			if err != nil || len(receipts) != 0 {
				return false
			}
			continue
		}
		files++
		if !e.Type().IsRegular() {
			return false
		}
		switch e.Name() {
		case "workflow.db", "workflow.db-shm", "workflow.db-wal":
		default:
			return false
		}
	}
	path := filepath.Join(root, "workflow.db")
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	if info.Size() == 0 {
		return files == 1
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return false
	}
	defer db.Close()
	rows, err := db.Query("SELECT name FROM sqlite_schema WHERE type='table'")
	if err != nil {
		return false
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil {
			return false
		}
		tables = append(tables, name)
	}
	if rows.Err() != nil {
		return false
	}
	for _, name := range tables {
		var exists bool
		if db.QueryRow(`SELECT EXISTS(SELECT 1 FROM "`+strings.ReplaceAll(name, `"`, `""`)+`")`).Scan(&exists) != nil || exists {
			return false
		}
	}
	return true
}

// Git reports ignored links without a slash. An ordinary file with the same
// name is never a cache directory.
func cacheDirectory(dir, path string, extra []string) (string, bool) {
	parts := strings.Split(path, "/")
	for i, name := range parts {
		if name == ".jtao" || name == ".git" || name == "" {
			break
		}
		rel := strings.Join(parts[:i+1], "/")
		switch name {
		case "node_modules", ".astro", ".generated", "__pycache__", ".nlab", "dist", "build", "target", "coverage",
			".cache", ".next", ".nuxt", ".turbo", ".vite", ".pytest_cache", ".mypy_cache", ".ruff_cache",
			".codegraph", ".code-review-graph", ".umi", ".umi-test", ".umi-production", ".tanstack", ".output", ".wxt", ".parcel-cache", ".svelte-kit", ".angular", "tmp":
		default:
			matched := rel == "tests/artifacts"
			for _, v := range extra {
				if strings.TrimSuffix(v, "/") == rel {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if i < len(parts)-1 {
			return rel, true
		}
		info, err := os.Lstat(filepath.Join(dir, rel))
		return rel, err == nil && info.Mode()&os.ModeSymlink != 0
	}
	return "", false
}

func safeCacheTree(path string) bool {
	return filepath.WalkDir(path, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch e.Name() {
		case ".env.local", ".worktreeinclude", ".git":
			return os.ErrInvalid
		}
		return nil
	}) == nil
}
