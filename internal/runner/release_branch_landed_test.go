package runner

import (
	"os"
	"strings"
	"testing"
)

func publishRepo(t *testing.T) (string, func(...string) string) {
	t.Helper()
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_NAMESPACE"} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	dir := initTestGitRepo(t)
	return dir, func(args ...string) string { t.Helper(); return integrationTestGit(t, dir, args...) }
}

func TestReleaseLanding(t *testing.T) {
	for _, tier := range []string{"ancestor", "bounded cherry", "squash", "trailer"} {
		t.Run(tier, func(t *testing.T) {
			dir, git := publishRepo(t)
			git("switch", "-c", "dev")
			if tier == "bounded cherry" {
				commitIntegrationTestFile(t, dir, "prior", "unmerged")
			}
			initial := git("rev-parse", "HEAD")
			commitIntegrationTestFile(t, dir, "a", "a")
			if tier == "squash" {
				commitIntegrationTestFile(t, dir, "b", "b")
			}
			head := git("rev-parse", "HEAD")
			git("switch", "main")
			landed := func(id string) bool {
				return IsReleaseBranchLanded(dir, "dev", head, initial, id, DefaultTargetRefs{"main", git("rev-parse", "HEAD")})
			}
			if landed("wi-1") {
				t.Fatal("premature release")
			}
			switch tier {
			case "ancestor":
				git("reset", "--hard", head)
			case "bounded cherry":
				git("cherry-pick", head)
			case "squash":
				git("merge", "--squash", "dev")
				git("commit", "-m", "squashed")
			case "trailer":
				git("commit", "--allow-empty", "-m", "resolved", "-m", "WorkItem: wi-10")
				if landed("wi-1") {
					t.Fatal("matched a prefix")
				}
				git("commit", "--allow-empty", "-m", "resolved", "-m", "WorkItem: wi-1")
			}
			if !landed("wi-1") {
				t.Fatal("missed landing")
			}
		})
	}
}

func TestPreparePublishBranchRebase(t *testing.T) {
	for _, path := range []string{"independent", "README.md"} {
		t.Run(path, func(t *testing.T) {
			dir, git := publishRepo(t)
			git("switch", "-c", "dev")
			commitIntegrationTestFile(t, dir, path, "local")
			before := git("rev-parse", "HEAD")
			git("switch", "main")
			commitIntegrationTestFile(t, dir, "README.md", "remote")
			git("update-ref", "refs/remotes/origin/main", "HEAD")
			git("switch", "dev")
			if err := PreparePublishBranch(t.Context(), dir); err != nil {
				t.Fatal(err)
			}
			if git("status", "--porcelain") != "" || IsRebaseInProgress(dir) || git("branch", "--show-current") != "dev" {
				t.Fatal("checkout not restored")
			}
			if path == "README.md" {
				if git("rev-parse", "HEAD") != before {
					t.Fatal("changed conflicting branch")
				}
			} else if git("rev-parse", "HEAD^") != BranchCommit(dir, "main") {
				t.Fatal("did not rebase")
			}
		})
	}
}

func TestPublishIntegrationStacksAndRotates(t *testing.T) {
	dir, git := publishRepo(t)
	base := BranchCommit(dir, "main")
	git("update-ref", "refs/remotes/origin/main", base)
	var active string
	for _, id := range []string{"one", "two"} {
		if err := PreparePublishBranch(t.Context(), dir); err != nil {
			t.Fatal(err)
		}
		source := addIntegrationTestWorktree(t, dir)
		commitIntegrationTestFile(t, source, id, id)
		head := integrationTestGit(t, source, "rev-parse", "HEAD")
		res, err := AdvancePublishFromWorktree(t.Context(), source, head, id)
		if err != nil || res.Status != "integrated" || !strings.HasPrefix(res.PrimaryBranch, "jtao/publish-") || active != "" && active != res.PrimaryBranch || BranchCommit(dir, "main") != base {
			t.Fatalf("%+v %v", res, err)
		}
		active = res.PrimaryBranch
	}
	if AheadOfDefaultCount(dir, active, ResolveDefaultTargetRefs(dir)) != 2 {
		t.Fatal("expected two pending commits")
	}
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	if err := PreparePublishBranch(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if git("branch", "--show-current") != active+"-2" {
		t.Fatal("did not rotate")
	}
}

func TestExplicitPublishNameAndRetry(t *testing.T) {
	dir, git := publishRepo(t)
	git("branch", "jtao/legacy/old")
	for _, id := range []string{"short", "legacy"} {
		wt := WorktreeHandle{Path: addIntegrationTestWorktree(t, dir), Enabled: true}
		writeIntegrationTestFile(t, wt.Path, id, id)
		name, err := CommitWorktreeRelease(wt, id, id)
		want := "jtao/" + id
		if id == "legacy" {
			want += "-" + hashText(wt.Path)[:6]
		}
		if err != nil || name != want {
			t.Fatalf("%s %v", name, err)
		}
		if retry, err := CommitWorktreeRelease(wt, id, id); err != nil || retry != name {
			t.Fatalf("retry: %s %v", retry, err)
		}
	}
}

func TestPartiallyLandedPublishTrailers(t *testing.T) {
	dir, git := publishRepo(t)
	git("switch", "-c", "dev")
	for _, id := range []string{"one", "two"} {
		commitIntegrationTestFile(t, dir, id, id)
		git("commit", "--amend", "-m", "feature", "-m", "WorkItem: "+id)
	}
	git("switch", "main")
	git("commit", "--allow-empty", "-m", "resolved", "-m", "WorkItem: one")
	if got := AheadOfDefaultCount(dir, "dev", DefaultTargetRefs{"main", git("rev-parse", "HEAD")}); got != 1 {
		t.Fatalf("pending: %d", got)
	}
}
