package runner

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type WorktreeHealth struct {
	Status        string          `json:"status"`
	Refreshing    bool            `json:"refreshing"`
	ScannedAt     time.Time       `json:"scannedAt"`
	FreeBytes     uint64          `json:"freeBytes"`
	TotalBytes    uint64          `json:"totalBytes"`
	WorktreeBytes int64           `json:"worktreeBytes"`
	WorktreeCount int             `json:"worktreeCount"`
	Worktrees     []WorktreeUsage `json:"worktrees"`
	Errors        []string        `json:"errors,omitempty"`
}

type WorktreeUsage struct {
	WorkspacePath string `json:"workspacePath"`
	Path          string `json:"path"`
	Bytes         int64  `json:"bytes"`
}

// The zero value serves stale data during refresh. Only one scan runs at a time.
type WorktreeHealthMonitor struct {
	mu         sync.Mutex
	roots      []string
	cached     WorktreeHealth
	cancel     context.CancelFunc
	generation uint64
}

func (m *WorktreeHealthMonitor) Invalidate() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reset()
}

func (m *WorktreeHealthMonitor) reset() {
	if m.cancel != nil {
		m.cancel()
	}
	m.generation++
	m.cached = WorktreeHealth{}
}

func (m *WorktreeHealthMonitor) Snapshot(roots []string) WorktreeHealth {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.Equal(roots, m.roots) {
		m.roots = slices.Clone(roots)
		m.reset()
	}
	if m.cancel == nil && time.Since(m.cached.ScannedAt) >= time.Minute {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		m.cancel = cancel
		go func(paths []string, generation uint64) {
			defer cancel()
			result := ScanWorktreeHealth(ctx, paths)
			m.mu.Lock()
			defer m.mu.Unlock()
			if generation == m.generation {
				m.cached = result
			}
			m.cancel = nil
		}(m.roots, m.generation)
	}
	out := m.cached
	if out.ScannedAt.IsZero() {
		out.Status = "pending"
		out.Worktrees = []WorktreeUsage{}
	}
	out.Refreshing = m.cancel != nil
	return out
}

func diskStatus(free, total uint64) string {
	if total == 0 {
		return "unknown"
	}
	switch ratio := float64(free) / float64(total); {
	case ratio < 0.05 && free < 15<<30:
		return "critical"
	case ratio < 0.15 && free < 40<<30:
		return "warning"
	default:
		return "ok"
	}
}

func ScanWorktreeHealth(ctx context.Context, roots []string) WorktreeHealth {
	h := WorktreeHealth{Worktrees: []WorktreeUsage{}}
	var stat unix.Statfs_t
	volume := strings.TrimSpace(os.Getenv("JTAO_WORKTREE_ROOT"))
	if volume == "" {
		volume = os.TempDir()
	}
	if err := unix.Statfs(volume, &stat); err != nil {
		h.Errors = append(h.Errors, err.Error())
	} else {
		h.FreeBytes = uint64(stat.Bavail) * uint64(stat.Bsize)
		h.TotalBytes = uint64(stat.Blocks) * uint64(stat.Bsize)
	}
	h.Status = diskStatus(h.FreeBytes, h.TotalBytes)
	seenRoots := map[string]bool{}
	seen := map[string]bool{}
	for _, root := range roots {
		if ctx.Err() != nil {
			break
		}
		if strings.TrimSpace(root) == "" {
			continue
		}
		root = filepath.Clean(root)
		if seenRoots[root] {
			continue
		}
		seenRoots[root] = true
		if !IsGitRepo(root) {
			continue
		}
		raw, err := exec.CommandContext(ctx, "git", "-C", root, "worktree", "list", "--porcelain", "-z").Output()
		if err != nil {
			h.Errors = append(h.Errors, root+": "+err.Error())
			continue
		}
		for field := range strings.SplitSeq(string(raw), "\x00") {
			path, ok := strings.CutPrefix(field, "worktree ")
			if !ok || seen[path] || !strings.HasPrefix(filepath.Base(filepath.Dir(path)), "jtao-wt-") {
				continue
			}
			if info, err := os.Lstat(path); err != nil || !info.IsDir() {
				continue
			}
			seen[path] = true
			h.Worktrees = append(h.Worktrees, WorktreeUsage{WorkspacePath: root, Path: path})
		}
	}
	h.WorktreeCount = len(h.Worktrees)
	var links sync.Map
	var wg sync.WaitGroup
	jobs := make(chan *WorktreeUsage)
	var mu sync.Mutex
	for range min(4, h.WorktreeCount) {
		wg.Go(func() {
			for item := range jobs {
				size, err := treeSize(ctx, item.Path, &links)
				item.Bytes = size
				if err != nil {
					mu.Lock()
					h.Errors = append(h.Errors, err.Error())
					mu.Unlock()
				}
			}
		})
	}
	for i := range h.Worktrees {
		jobs <- &h.Worktrees[i]
	}
	close(jobs)
	wg.Wait()
	for _, item := range h.Worktrees {
		h.WorktreeBytes += item.Bytes
	}
	h.ScannedAt = time.Now().UTC()
	return h
}

// WorktreeSize estimates logical bytes, counting a hardlinked file once.
func WorktreeSize(ctx context.Context, path string) (int64, error) {
	return treeSize(ctx, path, new(sync.Map))
}

func treeSize(ctx context.Context, path string, links *sync.Map) (int64, error) {
	var size int64
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
			if _, dup := links.LoadOrStore([2]uint64{uint64(st.Dev), uint64(st.Ino)}, true); dup {
				return nil
			}
		}
		size += info.Size()
		return nil
	})
	return size, err
}
