package workflow

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

const defaultScanMaxDepth = 4

var (
	registryMu sync.Mutex

	scanIgnoredDirs = map[string]bool{
		".git":         true,
		".hg":          true,
		".svn":         true,
		"node_modules": true,
		"vendor":       true,
		"dist":         true,
		"build":        true,
		"target":       true,
		".next":        true,
		".nuxt":        true,
		".output":      true,
		"__pycache__":  true,
		".venv":        true,
		"venv":         true,
		"Library":      true,
	}
)

type workspaceRegistryFile struct {
	Workspaces []string `json:"workspaces"`
}

// ResolveRegistryPath returns the global workspace registry path (~/.jtao/workspaces.json),
// honoring JTAO_REGISTRY_PATH or JTAO_STATE_DIR when set.
func ResolveRegistryPath() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv("JTAO_REGISTRY_PATH")); explicit != "" {
		return filepath.Abs(explicit)
	}
	if stateDir := strings.TrimSpace(os.Getenv("JTAO_STATE_DIR")); stateDir != "" {
		abs, err := filepath.Abs(stateDir)
		if err != nil {
			return "", fmt.Errorf("resolve JTAO_STATE_DIR: %w", err)
		}
		return filepath.Join(abs, "workspaces.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("resolve home directory for workspace registry: %w", err)
	}
	return filepath.Join(home, ".jtao", "workspaces.json"), nil
}

// HasWorkflowDB reports whether workspaceRoot already contains an initialized workflow.db
// without creating any files or directories.
func HasWorkflowDB(workspaceRoot string) bool {
	ws := strings.TrimSpace(workspaceRoot)
	if ws == "" {
		return false
	}
	absWS, err := filepath.Abs(ws)
	if err != nil {
		return false
	}
	dbPath := filepath.Join(absWS, ".jtao", "workflow", "workflow.db")
	info, err := os.Stat(dbPath)
	return err == nil && !info.IsDir()
}

// RegisterWorkspace records workspaceRoot in the global workspace registry.
// Under `go test`, it is a no-op unless JTAO_REGISTRY_PATH or JTAO_STATE_DIR is explicitly set.
func RegisterWorkspace(workspaceRoot string) error {
	return RegisterWorkspaces([]string{workspaceRoot})
}

// RegisterWorkspaces atomically adds one or more workspace roots to the global registry.
func RegisterWorkspaces(workspaceRoots []string) error {
	if testing.Testing() &&
		strings.TrimSpace(os.Getenv("JTAO_REGISTRY_PATH")) == "" &&
		strings.TrimSpace(os.Getenv("JTAO_STATE_DIR")) == "" {
		return nil
	}

	regPath, err := ResolveRegistryPath()
	if err != nil {
		return err
	}

	registryMu.Lock()
	defer registryMu.Unlock()

	existing, err := readRegistryFile(regPath)
	if err != nil {
		return err
	}

	seen := make(map[string]struct{}, len(existing)+len(workspaceRoots))
	for _, ws := range existing {
		seen[ws] = struct{}{}
	}
	changed := false
	for _, raw := range workspaceRoots {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			continue
		}
		if _, ok := seen[abs]; ok {
			continue
		}
		seen[abs] = struct{}{}
		existing = append(existing, abs)
		changed = true
	}
	if !changed {
		return nil
	}

	sort.Strings(existing)
	return writeRegistryFile(regPath, existing)
}

// ListRegisteredWorkspaces returns registered workspace paths that still have an initialized workflow.db.
func ListRegisteredWorkspaces() ([]string, error) {
	regPath, err := ResolveRegistryPath()
	if err != nil {
		return nil, err
	}

	registryMu.Lock()
	rawList, err := readRegistryFile(regPath)
	registryMu.Unlock()
	if err != nil {
		return nil, err
	}

	active := make([]string, 0, len(rawList))
	for _, ws := range rawList {
		if HasWorkflowDB(ws) {
			active = append(active, ws)
		}
	}
	return active, nil
}

// ScanWorkspaces walks rootDir up to maxDepth directory levels, registers every
// discovered workspace containing .jtao/workflow/workflow.db, and returns them sorted.
func ScanWorkspaces(rootDir string, maxDepth int) ([]string, error) {
	trimmed := strings.TrimSpace(rootDir)
	if trimmed == "" {
		return nil, fmt.Errorf("scan root directory is required")
	}
	absRoot, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, fmt.Errorf("resolve scan root: %w", err)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("scan root is not a directory: %s", absRoot)
	}
	if maxDepth <= 0 {
		maxDepth = defaultScanMaxDepth
	}

	var found []string
	err = filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}

		rel, relErr := filepath.Rel(absRoot, path)
		if relErr != nil {
			return nil
		}
		depth := 0
		if rel != "." {
			depth = strings.Count(rel, string(filepath.Separator)) + 1
			name := d.Name()
			if strings.HasPrefix(name, ".") || scanIgnoredDirs[name] {
				return filepath.SkipDir
			}
		}

		if HasWorkflowDB(path) {
			found = append(found, path)
		}
		if depth >= maxDepth {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Strings(found)
	if len(found) > 0 {
		if err := RegisterWorkspaces(found); err != nil {
			return found, err
		}
	}
	return found, nil
}

func readRegistryFile(regPath string) ([]string, error) {
	raw, err := os.ReadFile(regPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read workspace registry: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, nil
	}
	var parsed workspaceRegistryFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("parse workspace registry %s: %w", regPath, err)
	}
	seen := make(map[string]struct{}, len(parsed.Workspaces))
	clean := make([]string, 0, len(parsed.Workspaces))
	for _, ws := range parsed.Workspaces {
		trimmed := strings.TrimSpace(ws)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		clean = append(clean, trimmed)
	}
	sort.Strings(clean)
	return clean, nil
}

func writeRegistryFile(regPath string, workspaces []string) error {
	dir := filepath.Dir(regPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create registry directory: %w", err)
	}
	payload, err := json.MarshalIndent(workspaceRegistryFile{Workspaces: workspaces}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal workspace registry: %w", err)
	}
	payload = append(payload, '\n')

	tmp, err := os.CreateTemp(dir, "workspaces-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp registry file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp registry file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp registry file: %w", err)
	}
	if err := os.Rename(tmpPath, regPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace workspace registry: %w", err)
	}
	return nil
}
