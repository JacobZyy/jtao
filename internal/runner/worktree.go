package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// WorktreeHandle tracks an isolated git worktree created for a Solo run or Team node.
type WorktreeHandle struct {
	StrippedArtifacts       []string `json:"strippedArtifacts,omitempty"`
	StrippedAt              string   `json:"strippedAt,omitempty"`
	Enabled                 bool     `json:"enabled"`
	Provider                string   `json:"provider,omitempty"`
	OwnerRunID              string   `json:"ownerRunId,omitempty"`
	BaseRef                 string   `json:"baseRef"`
	Path                    string   `json:"path"`
	WorkspacePath           string   `json:"workspacePath"`
	InitialHead             string   `json:"initialHead"`
	SetupSource             string   `json:"setupSource,omitempty"`
	Preserved               bool     `json:"preserved"`
	CleanupReason           string   `json:"cleanupReason,omitempty"`
	Integrated              bool     `json:"integrated,omitempty"`
	IntegratedCommit        string   `json:"integratedCommit,omitempty"`
	IntegratedMessage       string   `json:"integratedMessage,omitempty"`
	IntegratedBranch        string   `json:"integratedBranch,omitempty"`
	IntegrationError        string   `json:"integrationError,omitempty"`
	IntegrationStatus       string   `json:"integrationStatus,omitempty"`
	ConflictFiles           []string `json:"conflictFiles,omitempty"`
	DirtyFiles              []string `json:"dirtyFiles,omitempty"`
	PrimaryHeadAtBlock      string   `json:"primaryHeadAtBlock,omitempty"`
	IntegrationNodeID       string   `json:"integrationNodeId,omitempty"`
	IntegrationVerifiedHead string   `json:"integrationVerifiedHead,omitempty"`
	IntegrationReceiptIDs   []string `json:"integrationReceiptIds,omitempty"`
}

// WorktreePrepareOptions configures host-aware worktree creation and setup execution.
type WorktreePrepareOptions struct {
	WorkspaceRoot string
	RunID         string
	BaseRef       string
	Provider      string
	SkipSetup     bool
	SetupTimeout  time.Duration
}

// WorktreeChanges summarizes git working tree and commit deltas inside a worktree.
type WorktreeChanges struct {
	Changed       bool     `json:"changed"`
	HasDirtyFiles bool     `json:"hasDirtyFiles"`
	HeadChanged   bool     `json:"headChanged"`
	Files         []string `json:"files,omitempty"`
	CurrentHead   string   `json:"currentHead"`
}

// WorktreeManager creates, inspects, and cleans up isolated git worktrees.
type WorktreeManager struct{}

// IsGitRepo reports whether dir resides inside a valid Git work tree.
func IsGitRepo(dir string) bool {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return false
	}
	out, err := runGit(trimmed, "rev-parse", "--is-inside-work-tree")
	return err == nil && out == "true"
}

// ResolveGitCommonDir returns the absolute shared git common directory for dir.
func ResolveGitCommonDir(dir string) (string, error) {
	out, err := runGit(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	return filepath.Clean(out), nil
}

// IsLinkedWorktree reports whether dir is a linked Git worktree (where .git is a file).
func IsLinkedWorktree(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil && !info.IsDir()
}

// Prepare creates a detached git worktree anchored at baseRef and runs any repository setup hook.
func (m WorktreeManager) Prepare(workspaceRoot, runID, baseRef string) (WorktreeHandle, error) {
	return m.PrepareWithOptions(context.Background(), WorktreePrepareOptions{
		WorkspaceRoot: workspaceRoot,
		RunID:         runID,
		BaseRef:       baseRef,
	})
}

// PrepareWithOptions creates an isolated detached git worktree and runs any resolved
// host/repository setup script (e.g. .jtao/worktree-setup.sh or .codex/environments/environment.toml).
func (WorktreeManager) PrepareWithOptions(ctx context.Context, opts WorktreePrepareOptions) (WorktreeHandle, error) {
	baseRef := strings.TrimSpace(opts.BaseRef)
	if baseRef == "" {
		baseRef = "HEAD"
	}
	safeRun := sanitizeDirToken(opts.RunID)
	parentBase := resolveWorktreeBaseDir(opts.Provider)
	if parentBase != "" {
		var err error
		parentBase, err = filepath.Abs(parentBase)
		if err != nil {
			return WorktreeHandle{}, err
		}
	}
	parentDir, err := os.MkdirTemp(parentBase, fmt.Sprintf("jtao-wt-%s-", safeRun))
	if err != nil {
		return WorktreeHandle{}, fmt.Errorf("create worktree temp dir: %w", err)
	}
	repoDir := filepath.Join(parentDir, sanitizeRepoFolderName(filepath.Base(opts.WorkspaceRoot)))

	if _, err := runGit(opts.WorkspaceRoot, "worktree", "add", "--detach", repoDir, baseRef); err != nil {
		// A failing post-checkout hook can leave a registered checkout behind.
		if info, statErr := os.Lstat(repoDir); statErr == nil && info.IsDir() && filepath.Dir(repoDir) == filepath.Clean(parentDir) {
			_, _ = runGit(opts.WorkspaceRoot, "worktree", "remove", "--force", "--", repoDir)
			_ = os.RemoveAll(parentDir)
			_, _ = runGit(opts.WorkspaceRoot, "worktree", "prune")
		} else {
			_ = os.Remove(parentDir)
		}
		return WorktreeHandle{}, fmt.Errorf("git worktree add: %w", err)
	}

	handle := WorktreeHandle{
		Enabled:       true,
		Provider:      strings.ToLower(strings.TrimSpace(opts.Provider)),
		OwnerRunID:    opts.RunID,
		BaseRef:       baseRef,
		Path:          repoDir,
		WorkspacePath: parentDir,
	}
	handle.InitialHead, err = runGit(repoDir, "rev-parse", "HEAD")
	if err != nil {
		return handle.preserve("prepare-failed"), fmt.Errorf("read worktree HEAD at %s: %w", repoDir, err)
	}
	// Bind the run to this registration, so a stale handle cannot remove a
	// replacement checkout even if somebody reuses the same path.
	gitDir, err := runGit(repoDir, "rev-parse", "--absolute-git-dir")
	if err == nil {
		err = os.Mkdir(handle.ownerMarker(gitDir), 0o700)
	}
	if err != nil {
		return handle.preserve("prepare-failed"), fmt.Errorf("mark worktree ownership at %s: %w", repoDir, err)
	}

	if !opts.SkipSetup {
		src, setupErr := RunWorktreeSetup(ctx, repoDir, opts.Provider, os.Environ(), opts.SetupTimeout)
		if src != nil {
			handle.SetupSource = src.ConfigPath
		}
		if setupErr != nil {
			return handle.preserve("setup-failed"), fmt.Errorf("%w (worktree preserved at %s)", setupErr, repoDir)
		}
	}

	return handle, nil
}

// DetectChanges reports dirty files or new commits inside a worktree (ignoring .jtao/ runtime files).
func (WorktreeManager) DetectChanges(h WorktreeHandle) (WorktreeChanges, error) {
	if !h.Enabled || h.Path == "" {
		return WorktreeChanges{}, nil
	}
	files, err := listPorcelainFiles(h.Path)
	if err != nil {
		return WorktreeChanges{}, err
	}
	currentHead, err := runGit(h.Path, "rev-parse", "HEAD")
	if err != nil {
		return WorktreeChanges{}, err
	}

	hasDirty := len(files) > 0
	headChanged := h.InitialHead != "" && currentHead != h.InitialHead

	return WorktreeChanges{
		Changed:       hasDirty || headChanged,
		HasDirtyFiles: hasDirty,
		HeadChanged:   headChanged,
		Files:         files,
		CurrentHead:   currentHead,
	}, nil
}

func resolveWorktreeBaseDir(provider string) string {
	if override := strings.TrimSpace(os.Getenv("JTAO_WORKTREE_ROOT")); override != "" {
		if err := os.MkdirAll(override, 0o755); err == nil {
			return override
		}
	}
	if !testing.Testing() && strings.ToLower(strings.TrimSpace(provider)) == "codex" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			codexWT := filepath.Join(home, ".codex", "worktrees")
			if info, err := os.Stat(codexWT); err == nil && info.IsDir() {
				return codexWT
			}
		}
	}
	return ""
}

func sanitizeRepoFolderName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." || trimmed == "/" {
		return "repo"
	}
	var b strings.Builder
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "repo"
	}
	return b.String()
}

func listPorcelainFiles(dir string) ([]string, error) {
	raw, err := runGitRaw(dir, "status", "--porcelain")
	if err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 4 {
			continue
		}
		pathPart := strings.TrimSpace(line[3:])
		if idx := strings.Index(pathPart, " -> "); idx >= 0 {
			pathPart = strings.TrimSpace(pathPart[idx+4:])
		}
		pathPart = strings.Trim(pathPart, `"`)
		if pathPart == "" || isJtaoRuntimePath(pathPart) {
			continue
		}
		files = append(files, pathPart)
	}
	return files, nil
}

func isJtaoRuntimePath(relPath string) bool {
	cleaned := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(relPath)), "./")
	return cleaned == ".jtao" || strings.HasPrefix(cleaned, ".jtao/")
}

func runGit(dir string, args ...string) (string, error) {
	raw, err := runGitRaw(dir, args...)
	return strings.TrimSpace(raw), err
}

func runGitRaw(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return strings.TrimSpace(string(out)), fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}

func sanitizeDirToken(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "run"
	}
	if b.Len() > 32 {
		return b.String()[:32]
	}
	return b.String()
}
