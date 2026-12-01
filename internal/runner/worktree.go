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
	Enabled                 bool     `json:"enabled"`
	Provider                string   `json:"provider,omitempty"`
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
	parentDir, err := os.MkdirTemp(parentBase, fmt.Sprintf("jtao-wt-%s-", safeRun))
	if err != nil {
		return WorktreeHandle{}, fmt.Errorf("create worktree temp dir: %w", err)
	}
	repoDir := filepath.Join(parentDir, sanitizeRepoFolderName(filepath.Base(opts.WorkspaceRoot)))

	if _, err := runGit(opts.WorkspaceRoot, "worktree", "add", "--detach", repoDir, baseRef); err != nil {
		_ = os.RemoveAll(parentDir)
		return WorktreeHandle{}, fmt.Errorf("git worktree add: %w", err)
	}
	head, err := runGit(repoDir, "rev-parse", "HEAD")
	if err != nil {
		_, _ = runGit(opts.WorkspaceRoot, "worktree", "remove", "--force", repoDir)
		_ = os.RemoveAll(parentDir)
		return WorktreeHandle{}, fmt.Errorf("read worktree HEAD: %w", err)
	}

	handle := WorktreeHandle{
		Enabled:       true,
		Provider:      strings.ToLower(strings.TrimSpace(opts.Provider)),
		BaseRef:       baseRef,
		Path:          repoDir,
		WorkspacePath: parentDir,
		InitialHead:   head,
	}

	if !opts.SkipSetup {
		src, setupErr := RunWorktreeSetup(ctx, repoDir, opts.Provider, os.Environ(), opts.SetupTimeout)
		if src != nil {
			handle.SetupSource = src.ConfigPath
		}
		if setupErr != nil {
			_, _ = runGit(opts.WorkspaceRoot, "worktree", "remove", "--force", repoDir)
			_ = os.RemoveAll(parentDir)
			return WorktreeHandle{}, setupErr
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

// Finalize preserves the worktree when edits exist or the run ended in an inspectable
// non-clean status, and removes it cleanly otherwise.
func (WorktreeManager) Finalize(workspaceRoot string, h WorktreeHandle, finalStatus string, preserveOnChange, forceCleanup bool) (WorktreeHandle, error) {
	if !h.Enabled || h.Path == "" {
		return h, nil
	}

	changes, err := (WorktreeManager{}).DetectChanges(h)
	if err != nil && !forceCleanup {
		h.Preserved = true
		h.CleanupReason = "detect-changes-error"
		return h, err
	}

	shouldPreserve := !forceCleanup && ((preserveOnChange && changes.Changed) || preserveForStatus(finalStatus))
	if shouldPreserve {
		h.Preserved = true
		if changes.Changed {
			h.CleanupReason = "changes-detected"
		} else {
			h.CleanupReason = "status-" + strings.ToLower(strings.TrimSpace(finalStatus))
		}
		return h, nil
	}

	_, rmErr := runGit(workspaceRoot, "worktree", "remove", "--force", h.Path)
	if h.WorkspacePath != "" {
		_ = os.RemoveAll(h.WorkspacePath)
	}
	h.Path = ""
	h.WorkspacePath = ""
	h.Preserved = false
	if forceCleanup {
		h.CleanupReason = "force-cleanup"
	} else {
		h.CleanupReason = "no-output"
	}
	return h, rmErr
}

func preserveForStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "blocked", "human-gate", "stopped", "failed", "backoff", "merge_pending":
		return true
	default:
		return false
	}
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
