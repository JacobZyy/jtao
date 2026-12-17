package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// StripWorktreeArtifacts removes ignored cache trees from an idle, owned checkout.
// Callers must exclude concurrent run/resume and persist the returned handle
// even on partial failure.
func StripWorktreeArtifacts(h WorktreeHandle) (WorktreeHandle, error) {
	if !h.Enabled || h.OwnerRunID == "" || h.InitialHead == "" || !filepath.IsAbs(h.Path) || filepath.Dir(h.Path) != h.WorkspacePath {
		return h, fmt.Errorf("invalid worktree handle")
	}
	primary, err := ResolvePrimaryWorktree(h.Path)
	if err != nil {
		return h, err
	}
	common, err := ResolveGitCommonDir(primary)
	if err != nil {
		return h, err
	}
	release, err := acquireIntegrationLock(context.Background(), filepath.Join(common, DefaultIntegrationLockName), h.OwnerRunID, h.Path, 0)
	if err != nil {
		return h, err
	}
	defer release()
	gitDir, reason, err := h.checkRegistration(common, primary, primary, false)
	if reason != "" {
		return h, fmt.Errorf("cannot strip worktree: %s (%v)", reason, err)
	}
	if reason, err := checkWorktreeActivity(gitDir, ""); reason != "" {
		return h, fmt.Errorf("cannot strip worktree: %s (%v)", reason, err)
	}
	raw, err := runGitRaw(h.Path, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--ignored=matching", "--untracked-files=normal", "--no-renames")
	if err != nil {
		return h, err
	}
	root, err := os.OpenRoot(h.Path)
	if err != nil {
		return h, err
	}
	defer root.Close()
	for entry := range strings.SplitSeq(raw, "\x00") {
		path, ignored := strings.CutPrefix(entry, "!! ")
		if !ignored {
			continue
		}
		// Only whole ignored trees, never parents inferred from a single ignored file.
		rel, ok := cacheDirectory(h.Path, path, nil)
		if !ok || rel != strings.TrimSuffix(path, "/") {
			continue
		}
		protected, err := runGitRaw(h.Path, "--literal-pathspecs", "ls-files", "--cached", "--others", "--exclude-standard", "-z", "--", rel)
		if err != nil {
			return h, err
		}
		if protected != "" || !safeCacheTree(filepath.Join(h.Path, rel)) {
			continue
		}
		if err := root.RemoveAll(rel); err != nil {
			return h, err
		}
		h.StrippedArtifacts = append(h.StrippedArtifacts, rel)
		h.StrippedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return h, nil
}
