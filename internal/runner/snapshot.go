package runner

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ScopedTree snapshots a commit, or the live checkout when ref is empty.
// The real index (including partial staging) is never read or changed.
func ScopedTree(dir, ref string) (string, error) {
	root, err := runGit(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	return withIndex(root, func(git indexGit) error {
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
		if ref == "" {
			if _, err := git(nil, "add", "-A", "--", ".", ":(exclude,top,glob)[.]jtao/**"); err != nil {
				return err
			}
		}
		_, err := git(nil, "rm", "-r", "--cached", "--ignore-unmatch", "--", ".jtao")
		return err
	})
}

type indexGit func([]byte, ...string) ([]byte, error)

func withIndex(root string, fill func(indexGit) error) (string, error) {
	tmp, err := os.MkdirTemp("", "jtao-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	git := func(stdin []byte, args ...string) ([]byte, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(tmp, "index"))
		cmd.Stdin = bytes.NewReader(stdin)
		out, err := cmd.Output()
		if e, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("git %s: %w: %s", args[0], err, e.Stderr)
		}
		return out, err
	}
	if err := fill(git); err != nil {
		return "", err
	}
	out, err := git(nil, "write-tree")
	return strings.TrimSpace(string(out)), err
}

func ScopedDiff(dir, base, current string) (string, error) {
	if base == "" || current == "" {
		return "", fmt.Errorf("missing scoped Git tree")
	}
	return runGitRaw(dir, "diff", "--no-ext-diff", "--no-textconv", "--no-color", base, current, "--", ":(exclude,top,glob)[.]jtao/**")
}

// CombineWorktrees projects Team writers' changes onto a private index.
// Conflicting patches fail closed rather than silently dropping a writer.
func CombineWorktrees(root, tree string, writers []WorktreeHandle) (string, error) {
	if len(writers) == 0 {
		return tree, nil
	}
	return withIndex(root, func(git indexGit) error {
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
