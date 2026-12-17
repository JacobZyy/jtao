package runner

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/JacobZyy/jtao/internal/configfile"
)

type worktreeConfig struct {
	SharedCacheEnabled bool     `json:"sharedCacheEnabled"`
	ExtraCleanupCaches []string `json:"extraCleanupCaches"`
}

func loadWorktreeConfig() worktreeConfig {
	path, err := configfile.ResolvePath()
	if err != nil {
		return worktreeConfig{}
	}
	doc, err := configfile.Read(path)
	if err != nil {
		return worktreeConfig{}
	}
	cfg := worktreeConfig{SharedCacheEnabled: true}
	if raw := doc["worktree"]; raw != nil && json.Unmarshal(raw, &cfg) != nil {
		return worktreeConfig{}
	}
	return cfg
}

func regularContents(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	return os.ReadFile(path)
}

func identicalFiles(dir, primary, name string) bool {
	a, err := regularContents(filepath.Join(dir, name))
	if err != nil {
		return false
	}
	b, err := regularContents(filepath.Join(primary, name))
	return err == nil && sha256.Sum256(a) == sha256.Sum256(b)
}

// Only link into an absent destination. Never overwrite a local install.
func shareNodeModules(dir, primary string) error {
	target := filepath.Join(primary, "node_modules")
	dest := filepath.Join(dir, "node_modules")
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		return nil
	}
	if info, err := os.Lstat(target); err != nil || !info.IsDir() {
		return nil
	}
	for _, root := range []string{dir, primary} {
		for _, marker := range []string{"pnpm-workspace.yaml", "pnpm-workspace.yml", "lerna.json", "nx.json", "rush.json", "turbo.json", ".claude/worktree-setup.sh"} {
			if _, err := os.Lstat(filepath.Join(root, marker)); !os.IsNotExist(err) {
				return nil
			}
		}
		// Separate packages can exist even without an explicit workspace declaration.
		nested, err := runGitRaw(root, "ls-files", "--cached", "--others", "--exclude-standard", "-z", "--", ":(glob)*/**/package.json")
		if err != nil || nested != "" {
			return nil
		}
		if source, err := ResolveWorktreeSetup("codex", root); err != nil || source != nil {
			return nil
		}
	}
	manifest, err := regularContents(filepath.Join(dir, "package.json"))
	var pkg map[string]json.RawMessage
	if err != nil || json.Unmarshal(manifest, &pkg) != nil || pkg == nil || pkg["workspaces"] != nil || !identicalFiles(dir, primary, "package.json") {
		return nil
	}
	found := false
	for _, name := range []string{"package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", "bun.lock", "bun.lockb"} {
		_, a := os.Lstat(filepath.Join(dir, name))
		_, b := os.Lstat(filepath.Join(primary, name))
		if os.IsNotExist(a) && os.IsNotExist(b) {
			continue
		}
		if !identicalFiles(dir, primary, name) {
			return nil
		}
		found = true
	}
	if !found {
		return nil
	}
	// A directory-only ignore rule does not cover the new symlink.
	if _, err := runGit(dir, "check-ignore", "-q", "--", "node_modules"); err != nil {
		return nil
	}
	return os.Symlink(target, dest)
}

func worktreeEnv(dir string, env []string, shared bool) ([]string, string) {
	if dir == "" || !IsLinkedWorktree(dir) {
		return env, ""
	}
	primary, err := ResolvePrimaryWorktree(dir)
	if err != nil {
		return env, ""
	}
	out := make([]string, 0, len(env)+2)
	for _, entry := range env {
		if !strings.HasPrefix(entry, "JTAO_PRIMARY_WORKTREE=") {
			out = append(out, entry)
		}
	}
	out = append(out, "JTAO_PRIMARY_WORKTREE="+primary)
	if shared && envLookup(env, "CARGO_TARGET_DIR") == "" {
		if info, err := os.Stat(filepath.Join(dir, "Cargo.toml")); err == nil && info.Mode().IsRegular() {
			out = append(out, "CARGO_TARGET_DIR="+filepath.Join(primary, "target"))
		}
	}
	return out, primary
}
