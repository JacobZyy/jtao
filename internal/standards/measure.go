package standards

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

func sortedKeys(m counts) []string { return slices.Sorted(maps.Keys(m)) }

func git(ctx context.Context, root string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if exit, ok := err.(*exec.ExitError); ok {
		return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(string(exit.Stderr)))
	}
	return string(out), err
}

func repository(ctx context.Context, dir string) (string, error) {
	root, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil && (strings.Contains(err.Error(), "not a git repository") || strings.Contains(err.Error(), "must be run in a work tree")) {
		return "", nil
	}
	return strings.TrimSuffix(root, "\n"), err
}

func changedFiles(ctx context.Context, root string, exclude []string) (map[string]bool, error) {
	changed := map[string]bool{}
	// Separate index and worktree diffs also work before the initial commit.
	// Exclude .jtao/ runtime state only during untracked discovery; tracked files under .jtao/ stay in scope.
	queries := []struct {
		args        []string
		excludeJtao bool
	}{
		{args: []string{"ls-files", "--others", "--exclude-standard", "-z"}, excludeJtao: true},
		{args: []string{"diff", "--cached", "--diff-filter=d", "--no-renames", "--name-only", "-z"}, excludeJtao: false},
		{args: []string{"diff", "--diff-filter=d", "--no-renames", "--name-only", "-z"}, excludeJtao: false},
	}
	for _, q := range queries {
		out, err := git(ctx, root, q.args...)
		if err != nil {
			return nil, err
		}
		for _, file := range strings.Split(out, "\x00") {
			if file == "" || excluded(file, exclude) || (q.excludeJtao && strings.HasPrefix(file, ".jtao/")) {
				continue
			}
			changed[file] = true
			for dir := path.Dir(file); ; dir = path.Dir(dir) {
				changed[dir] = true
				if dir == "." {
					break
				}
			}
		}
	}
	return changed, nil
}

func source(file string) bool {
	switch strings.ToLower(path.Ext(file)) {
	case ".go", ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".mts", ".cts", ".py", ".pyi", ".rs", ".java", ".kt", ".kts", ".scala", ".c", ".cc", ".cpp", ".h", ".hpp", ".cs", ".swift", ".rb", ".php", ".lua", ".sh", ".bash", ".vue", ".svelte", ".css", ".scss", ".html", ".sql", ".dart", ".ex", ".exs", ".zig":
		return true
	}
	return false
}

// Match repository-relative patterns against the file or any ancestor.
// A ** component consumes zero or more directory levels.
func matchesExclude(pattern, file string) bool {
	part, rest, more := strings.Cut(pattern, "/")
	for {
		name, tail, hasTail := strings.Cut(file, "/")
		if part != "**" {
			ok, _ := path.Match(part, name)
			return ok && (!more || (hasTail && matchesExclude(rest, tail)))
		}
		if !more || matchesExclude(rest, file) {
			return true
		}
		if !hasTail {
			return false
		}
		file = tail
	}
}

func excluded(file string, patterns []string) bool {
	for part := range strings.SplitSeq(file, "/") {
		if part == ".git" || part == "node_modules" {
			return true
		}
	}
	for _, pattern := range patterns {
		if matchesExclude(strings.TrimSuffix(strings.TrimPrefix(pattern, "./"), "/"), file) {
			return true
		}
	}
	return false
}

func measure(ctx context.Context, root string, c config, changed bool, freezeOutput string) (snapshot, error) {
	layers, exclude := c.Layers, c.Exclude
	trackedOut, err := git(ctx, root, "ls-files", "--cached", "-z")
	if err != nil {
		return nil, err
	}
	untrackedOut, err := git(ctx, root, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	var scope map[string]bool
	if changed {
		scope, err = changedFiles(ctx, root, exclude)
		if err != nil {
			return nil, err
		}
	}
	data := snapshot{directories: {}, lines: {}, duplicates: {}, reverse: {}}
	entries := map[string]bool{}
	seenFiles := map[string]bool{}
	var files []string
	targets := map[string]bool{}
	countEntry := func(file string) {
		for child := file; child != "." && !entries[child]; child = path.Dir(child) {
			entries[child] = true
			parent := path.Dir(child)
			if !changed || scope[parent] {
				data[directories][parent]++
			}
		}
	}
	// Include the directory entry about to be created by --freeze so a
	// subsequent check observes the same baseline, even for a custom config.
	if freezeOutput != "" {
		abs, err := filepath.Abs(freezeOutput)
		if err != nil {
			return nil, err
		}
		if dir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
			abs = filepath.Join(dir, filepath.Base(abs))
		}
		if rel, err := filepath.Rel(root, abs); err == nil && filepath.IsLocal(rel) && !excluded(filepath.ToSlash(rel), exclude) && !strings.HasPrefix(filepath.ToSlash(rel), ".jtao/") {
			cmd := exec.CommandContext(ctx, "git", "check-ignore", "-q", "--", rel)
			cmd.Dir = root
			if err := cmd.Run(); err != nil {
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
					return nil, err
				}
				countEntry(filepath.ToSlash(rel))
			}
		}
	}
	addDiscovered := func(out string, excludeJtao bool) error {
		for _, file := range strings.Split(out, "\x00") {
			if file == "" || excluded(file, exclude) || seenFiles[file] || (excludeJtao && strings.HasPrefix(file, ".jtao/")) {
				continue
			}
			info, err := os.Lstat(filepath.Join(root, file))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				continue
			}
			seenFiles[file] = true
			countEntry(file)
			if source(file) {
				files = append(files, file)
				if !changed || scope[file] {
					targets[file] = true
				}
			}
		}
		return nil
	}
	if err := addDiscovered(trackedOut, false); err != nil {
		return nil, err
	}
	if err := addDiscovered(untrackedOut, true); err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return data, nil
	}
	if p, enabled := c.Rules[fileNaming]; enabled {
		data[fileNaming] = namingCounts(files, targets, p)
	}
	module, err := modulePath(root, layers)
	if err != nil {
		return nil, err
	}
	index := newIndex()
	// Index only windows of interest, then probe unchanged files for matches.
	for _, file := range files {
		if !targets[file] {
			continue
		}
		body, err := os.ReadFile(filepath.Join(root, file))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		n := bytes.Count(body, []byte{'\n'})
		if len(body) > 0 && body[len(body)-1] != '\n' {
			n++
		}
		data[lines][file] = n
		index.add(file, body, true)
		if len(layers) > 0 {
			n, err := reverseCount(file, body, module, layers)
			if err != nil {
				return nil, err
			}
			data[reverse][file] = n
		}
	}
	if changed && len(index.windows) > 0 {
		for _, file := range files {
			if targets[file] {
				continue
			}
			body, err := os.ReadFile(filepath.Join(root, file))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			index.add(file, body, false)
		}
	}
	data[duplicates] = index.counts()
	return data, nil
}
