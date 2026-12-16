package runner

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func snapshotGit(dir, index string, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"--no-replace-objects", "-c", "core.fsmonitor=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_ATTR_SOURCE":
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	cmd.Stdin = bytes.NewReader(stdin)
	out, err := cmd.Output()
	if e, ok := err.(*exec.ExitError); ok {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, e.Stderr)
	}
	return out, err
}

func copySnapshotIndex(source, target string) error {
	f, err := os.Open(source)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	// A newer timestamp can hide same-size edits from Git's racy-index check.
	stamp := info.ModTime().Truncate(time.Second)
	dst, err := os.Create(target)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, f)
	closeErr := dst.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Chtimes(target, stamp, stamp)
}

// ScopedTree snapshots a commit, or the live checkout when ref is empty.
func ScopedTree(dir, ref string) (string, error) {
	out, err := snapshotGit(dir, "", nil, "rev-parse", "--show-toplevel", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return "", err
	}
	root, source, _ := strings.Cut(strings.TrimSuffix(string(out), "\n"), "\n")
	return withIndex(root, func(git indexGit, index string) error {
		clean := false
		if ref == "" || ref == "HEAD" {
			// Validate the exact bytes we will use, even if another process stages files concurrently.
			if copySnapshotIndex(source, index) == nil {
				_, err := git(nil, "diff", "--cached", "--quiet", "HEAD", "--")
				clean = err == nil
			}
			if !clean {
				if err := os.Remove(index); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
		}
		if !clean {
			seed := ref
			if seed == "" {
				seed = "HEAD"
				if _, err := git(nil, "rev-parse", "--verify", "HEAD"); err != nil {
					seed = "--empty"
				}
			}
			if _, err := git(nil, "read-tree", seed); err != nil {
				return err
			}
		}
		if ref != "" {
			return nil
		}
		// Keep runtime files out of the index entirely, then refresh tracked settings only.
		if _, err := git(nil, "add", "-A", "--", ".", ":(exclude,top,glob)[.]jtao/**"); err != nil {
			return err
		}
		tracked, err := git(nil, "ls-files", "-z", "--", ".jtao")
		if err != nil || len(tracked) == 0 {
			return err
		}
		_, err = git(nil, "add", "-u", "--", ".jtao")
		return err
	})
}

type indexGit func([]byte, ...string) ([]byte, error)

func withIndex(root string, fill func(indexGit, string) error) (string, error) {
	tmp, err := os.MkdirTemp("", "jtao-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	index := filepath.Join(tmp, "index")
	git := func(stdin []byte, args ...string) ([]byte, error) { return snapshotGit(root, index, stdin, args...) }
	if err := fill(git, index); err != nil {
		return "", err
	}
	out, err := git(nil, "write-tree")
	return strings.TrimSpace(string(out)), err
}

func ScopedDiff(dir, base, current string) (string, error) {
	if base == "" || current == "" {
		return "", fmt.Errorf("missing scoped Git tree")
	}
	out, err := snapshotGit(dir, "", nil, "diff", "--no-ext-diff", "--no-textconv", "--no-color", base, current, "--")
	return string(out), err
}

// CombineWorktrees projects Team writers' changes onto a private index.
// Conflicting patches fail closed rather than silently dropping a writer.
func CombineWorktrees(root, tree string, writers []WorktreeHandle) (string, error) {
	if len(writers) == 0 {
		return tree, nil
	}
	return withIndex(root, func(git indexGit, _ string) error {
		if _, err := git(nil, "read-tree", tree); err != nil {
			return err
		}
		for _, wt := range writers {
			base, err := ScopedTree(wt.Path, wt.InitialHead)
			if err != nil {
				return err
			}
			current, err := ScopedTree(wt.Path, "")
			if err != nil {
				return err
			}
			if base == current {
				continue
			}
			patch, err := git(nil, "diff", "--no-ext-diff", "--no-textconv", "--binary", base, current)
			if err != nil {
				return err
			}
			if _, err = git(patch, "apply", "--cached", "--whitespace=nowarn", "-"); err != nil {
				return err
			}
		}
		return nil
	})
}
