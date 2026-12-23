package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

func (h WorktreeHandle) validOwnerPath() bool {
	return h.Enabled && filepath.IsAbs(h.Path) && filepath.Clean(h.Path) == h.Path && filepath.Dir(h.Path) == h.WorkspacePath &&
		strings.TrimSpace(h.OwnerRunID) != "" && h.InitialHead != "" &&
		strings.HasPrefix(filepath.Base(h.WorkspacePath), "jtao-wt-"+sanitizeDirToken(h.OwnerRunID)+"-")
}

// ForceRemoveOwned requires an exclusive work item lease. The caller stages
// its database CAS in guard and commits it only after Git succeeds.
func (h WorktreeHandle) ForceRemoveOwned(ctx context.Context, root, expectedHead string, guard func() error) (int64, string, error) {
	if !h.validOwnerPath() || expectedHead == "" || guard == nil {
		return 0, "invalid-worktree", nil
	}
	common, err := ResolveGitCommonDir(root)
	if err != nil {
		return 0, "repository-check-failed", err
	}
	release, err := acquireIntegrationLock(ctx, filepath.Join(common, DefaultIntegrationLockName), h.OwnerRunID, h.Path, 0)
	if errors.Is(err, os.ErrExist) {
		return 0, "integration-locked", nil
	}
	if err != nil {
		return 0, "lock-failed", err
	}
	defer release()
	primary, err := ResolvePrimaryWorktree(root)
	if err != nil {
		return 0, "primary-check-failed", err
	}
	gitDir, reason, err := h.checkRegistration(common, root, primary, true)
	if reason != "" {
		return 0, reason, err
	}
	size, err := WorktreeSize(ctx, h.Path)
	if err != nil {
		return 0, "size-check-failed", err
	}
	// Sizing can take time. Revalidate the registration before staging deletion.
	current, reason, err := h.checkRegistration(common, root, primary, true)
	if reason != "" {
		return 0, reason, err
	}
	if current != gitDir {
		return 0, "registration-changed", nil
	}
	if err := guard(); err != nil {
		return 0, "state-changed", err
	}
	head, err := runGit(h.Path, "rev-parse", "--verify", "HEAD")
	if err != nil || head != expectedHead {
		return 0, "head-changed", err
	}
	if reason, err := checkWorktreeActivity(gitDir, expectedHead); reason != "" {
		return 0, reason, err
	}
	for _, dir := range []string{common, gitDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return 0, "activity-check-failed", err
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".lock") && entry.Name() != DefaultIntegrationLockName {
				return 0, "git-operation-in-progress", nil
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, "cancelled", err
	}
	if _, err := runGit(primary, "worktree", "remove", "--force", "--", h.Path); err != nil {
		return 0, "remove-failed", err
	}
	// A sibling file belongs to the user. Never recursively remove the parent.
	_ = os.Remove(h.WorkspacePath)
	return size, "", nil
}
