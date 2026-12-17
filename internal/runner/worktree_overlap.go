package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type OverlapPeer struct {
	WorkItemID string   `json:"workItemId"`
	Files      []string `json:"files"`
}
type MergePreview struct {
	Status        string   `json:"status"`
	PrimaryHead   string   `json:"primaryHead"`
	SourceHead    string   `json:"sourceHead"`
	ConflictFiles []string `json:"conflictFiles,omitempty"`
}
type WorktreePreview struct {
	Files []string
	Merge *MergePreview
}

type previewKey struct{ primary, path string }
type previewEntry struct {
	value   WorktreePreview
	expires time.Time
	running bool
}

var previews = struct {
	sync.Mutex
	entries map[previewKey]previewEntry
	slots   chan struct{}
}{entries: make(map[previewKey]previewEntry), slots: make(chan struct{}, 4)}

// CachedWorktreePreview never waits for Git. Cold reads return an empty
// snapshot and stale reads keep their last result during refresh.
func CachedWorktreePreview(primary, path string) WorktreePreview {
	key := previewKey{primary, path}
	previews.Lock()
	defer previews.Unlock()
	entry := previews.entries[key]
	now := time.Now()
	if entry.running || now.Before(entry.expires) {
		return entry.value
	}
	for k, e := range previews.entries {
		if !e.running && now.Sub(e.expires) > time.Minute {
			delete(previews.entries, k)
		}
	}
	entry.running = true
	previews.entries[key] = entry
	go func() {
		previews.slots <- struct{}{}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		value := inspectPreview(ctx, primary, path)
		previews.Lock()
		previews.entries[key] = previewEntry{value: value, expires: time.Now().Add(15 * time.Second)}
		<-previews.slots
		previews.Unlock()
	}()
	return entry.value
}

func inspectPreview(ctx context.Context, primary, path string) WorktreePreview {
	git := func(dir string, args ...string) string {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1")
		out, err := cmd.Output()
		if err != nil {
			return ""
		}
		return strings.TrimSuffix(string(out), "\n")
	}
	common := git(primary, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if common == "" || common != git(path, "rev-parse", "--path-format=absolute", "--git-common-dir") {
		return WorktreePreview{}
	}
	head, source := git(primary, "rev-parse", "HEAD"), git(path, "rev-parse", "HEAD")
	if head == "" || source == "" {
		return WorktreePreview{}
	}
	var result WorktreePreview
	// Include committed, staged, unstaged and untracked work for sibling warnings.
	for _, raw := range []string{
		git(path, "diff", "--no-renames", "--name-only", "-z", head+"..."+source),
		git(path, "diff", "--no-renames", "--name-only", "-z", source),
		git(path, "ls-files", "--others", "--exclude-standard", "-z"),
	} {
		for _, f := range strings.Split(raw, "\x00") {
			if f != "" {
				result.Files = append(result.Files, f)
			}
		}
	}
	slices.Sort(result.Files)
	result.Files = slices.Compact(result.Files)
	// merge-tree only considers commits. Redirect even transient Git objects
	// away from the repository, leaving refs, index and working files untouched.
	tmp, err := os.MkdirTemp("", "jtao-preview-*")
	if err != nil {
		return result
	}
	defer os.RemoveAll(tmp)
	cmd := exec.CommandContext(ctx, "git", "merge-tree", "--write-tree", "--name-only", "-z", head, source)
	cmd.Dir = path
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_OBJECT_DIRECTORY="+tmp, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+filepath.Join(common, "objects"))
	out, err := cmd.Output()
	p := &MergePreview{Status: "clean", PrimaryHead: head, SourceHead: source}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return result
		}
		p.Status = "conflict"
		_, rest, ok := strings.Cut(string(out), "\x00")
		if !ok {
			return result
		}
		for _, f := range strings.Split(rest, "\x00") {
			if f == "" {
				break
			}
			p.ConflictFiles = append(p.ConflictFiles, f)
		}
	}
	result.Merge = p
	return result
}
