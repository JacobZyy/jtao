package standards

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s %v", args, out, err)
	}
}

func repo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	runGit(t, root, "init", "-q")
	return root
}

func put(t *testing.T, dir, file, body string) {
	t.Helper()
	name := filepath.Join(dir, file)
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func check(t *testing.T, root string, o Options, want string) Report {
	t.Helper()
	r, err := Check(t.Context(), root, o)
	if r.Status != want || (err != nil) != (want == "FAIL" || want == "measure-error") {
		t.Fatalf("want %s got %+v err=%v", want, r, err)
	}
	return r
}

func TestFreezeRatchet(t *testing.T) {
	root := repo(t)
	set := func(n int) { put(t, root, "a.py", strings.Repeat("pass\n", n)) }
	set(405)
	runGit(t, root, "add", "a.py")
	r := check(t, root, Options{}, "STOCK")
	if len(r.Findings) != 1 || r.Findings[0].Actual != 405 || len(r.Skipped) != 1 {
		t.Fatal(r)
	}
	check(t, root, Options{Strict: true}, "FAIL")
	freeze := Options{Freeze: true}
	check(t, root, freeze, "FROZEN")
	check(t, root, Options{}, "PASS")
	set(406)
	check(t, root, freeze, "FROZEN")
	check(t, root, Options{}, "FAIL")
	set(402)
	check(t, root, freeze, "FROZEN")
	set(403)
	check(t, root, Options{}, "FAIL")
	set(400)
	r = check(t, root, freeze, "FROZEN")
	if len(r.Recovered) != 1 || r.Recovered[0] != "a.py" {
		t.Fatal(r)
	}
	set(401)
	check(t, root, Options{}, "FAIL")
}

func TestScopeAndWindows(t *testing.T) {
	root := repo(t)
	body := "a b\nc\nd\ne\nf\ng\nh\n"
	put(t, root, "old.ts", body)
	put(t, root, "old.py", strings.Repeat("pass\n", 401))
	put(t, root, "lib/a.js", "old")
	runGit(t, root, "add", ".")
	runGit(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "base")
	check(t, root, Options{Changed: true, Strict: true}, "PASS")
	put(t, root, "lib/a.js", "  a  b\n\nc\nd\ne\nf\ng\nh")
	put(t, root, "lib/new file.rs", body)
	runGit(t, root, "add", "lib/new file.rs")
	put(t, root, "untracked.go", body)
	r := check(t, root, Options{Changed: true}, "STOCK")
	if len(r.Findings) != 3 {
		t.Fatal(r)
	}
	for _, f := range r.Findings {
		if f.Rule != duplicates || f.Actual != 7 || (!strings.HasPrefix(f.Path, "lib/") && f.Path != "untracked.go") {
			t.Fatal(f)
		}
	}
	put(t, root, "lib/a.js", "short")
	r = check(t, root, Options{Changed: true}, "STOCK")
	if len(r.Findings) != 2 || r.Findings[0].Actual != 7 {
		t.Fatal(r)
	}
}

func TestWindowBoundary(t *testing.T) {
	idx := newIndex()
	body := "a\nb\nc\nd\ne\nf\n"
	idx.add("one", []byte(body+body), true)
	idx.add("two", []byte("a\nb\nc\nd\ne"), true)
	if len(idx.counts()) != 0 {
		t.Fatal(idx.counts())
	}
	idx.add("three", []byte(body), true)
	if got := idx.counts(); got["one"] != 12 || got["three"] != 6 || len(got) != 2 {
		t.Fatal(got)
	}
}

func TestLayersAndConfig(t *testing.T) {
	root := repo(t)
	put(t, root, "go.mod", "module example.com/test\n")
	put(t, root, "core/a.go", `package core
 import (
 _ "example.com/test/ui/pages"
 alias "example.com/test/uix"
 "fmt"
 )
 `)
	put(t, root, "ui/a.go", `package ui; import "example.com/test/core"`)
	put(t, root, "core/b.tsx", `
 // import "../ui/ignored"
 /* require("ui/no") */
 const text = "import '../ui/ignored'"
 import type {
 T
 } from '../ui/type'
 export {foo} from "ui/lib"
 import "../ui/css"
 const x = require('../ui/x')
 const y = import("../ui/y")
 import "uix"
 `)
	runGit(t, root, "add", ".")
	put(t, root, "custom.json", `{"layers":["ui/","core"],"rules":{"fileLines":{"budget":1,"exempt":{"core/b.tsx":"fixture","core/a.go":"fixture"}},"reverseDependencies":{"budget":0}},"baselines":{}}`)
	r := check(t, root, Options{Config: "custom.json"}, "FAIL")
	if len(r.Skipped) != 0 || len(r.Findings) != 2 || r.Findings[0].Rule != reverse || r.Findings[0].Actual != 1 || r.Findings[1].Actual != 5 {
		t.Fatal(r)
	}
	put(t, root, "core/a.go", "bad")
	check(t, root, Options{Config: "custom.json"}, "measure-error")
}

func TestInvalidPolicy(t *testing.T) {
	root := repo(t)
	for _, body := range []string{`{"rules":{"fileLines":{"exempt":{"x":" "}}}}`, `{"rules":{"fileLines":{"budget":-1}}}`, `{"layers":["a","a/"]}`, `{"baselines":{"oops":{}}}`, `{"budget":4}`, `null`, `{}{}`} {
		put(t, root, "config.json", body)
		if _, err := Check(t.Context(), root, Options{Config: "config.json", Freeze: true}); err == nil {
			t.Error(body)
		}
	}
}

func TestNoRepoAndDeleted(t *testing.T) {
	check(t, t.TempDir(), Options{Strict: true}, "SKIP")
	root := repo(t)
	check(t, root, Options{}, "STOCK")
	put(t, root, "missing.rs", "x")
	runGit(t, root, "add", ".")
	if err := os.Remove(filepath.Join(root, "missing.rs")); err != nil {
		t.Fatal(err)
	}
	check(t, root, Options{Changed: true, Strict: true}, "PASS")
	check(t, root, Options{Freeze: true}, "FROZEN")
}

func TestDirectoryAndLanguageBudgets(t *testing.T) {
	root := repo(t)
	for i, ext := range []string{"go", "ts", "js", "py", "rs", "java", "c", "tsx", "txt"} {
		put(t, root, fmt.Sprintf("src/%d/file.%s", i, ext), strings.Repeat(ext+"\n", 400)+"last")
	}
	runGit(t, root, "add", ".")
	r := check(t, root, Options{}, "STOCK")
	if len(r.Findings) != 9 || r.Findings[0] != (Finding{directories, "src", 9, 8, 8, "STOCK"}) {
		t.Fatal(r)
	}
	for _, f := range r.Findings[1:] {
		if f.Rule != lines || f.Actual != 401 {
			t.Fatal(f)
		}
	}
}

func TestSkippedEntriesAndExclude(t *testing.T) {
	root := repo(t)
	put(t, root, ".jtao/standards.json", `{"exclude":["deps/","**/*.generated.ts","packages/*/vendor"]}`)
	for _, file := range []string{"deps/deep/a.ts", "src/a.generated.ts", "packages/x/vendor/b.ts", "src/node_modules/c.ts"} {
		put(t, root, file, strings.Repeat("x\n", 401))
	}
	put(t, root, "deps-extra/a.ts", "ok")
	if err := os.Symlink("deps/deep/a.ts", filepath.Join(root, "link.ts")); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".")
	if err := os.Symlink("absent", filepath.Join(root, "untracked.ts")); err != nil {
		t.Fatal(err)
	}
	check(t, root, Options{Strict: true, Changed: true}, "PASS")
	check(t, root, Options{Freeze: true}, "FROZEN")
	check(t, root, Options{}, "PASS")
	put(t, root, "deps-extra/a.ts", strings.Repeat("x\n", 401))
	r := check(t, root, Options{}, "FAIL")
	if len(r.Findings) != 1 || r.Findings[0].Path != "deps-extra/a.ts" {
		t.Fatal(r)
	}
}

func TestUntrackedScope(t *testing.T) {
	root := repo(t)
	put(t, root, ".gitignore", "ignored.go\n")
	for _, file := range []string{"ignored.go", ".jtao/tmp.go", "new file.go"} {
		put(t, root, file, strings.Repeat("pass\n", 401))
	}
	for _, changed := range []bool{false, true} {
		r := check(t, root, Options{Changed: changed, Strict: true}, "FAIL")
		if len(r.Findings) != 1 || r.Findings[0].Path != "new file.go" {
			t.Fatal(r)
		}
	}
}

func TestTrackedJtaoFilesCheckedWhileUntrackedExcluded(t *testing.T) {
	root := repo(t)
	put(t, root, "main.go", "package main\n")
	runGit(t, root, "add", "main.go")
	runGit(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "base")

	// Stage a tracked violating file under .jtao/ alongside an untracked runtime file under .jtao/.
	put(t, root, ".jtao/tracked.go", strings.Repeat("pass\n", 401))
	runGit(t, root, "add", ".jtao/tracked.go")
	put(t, root, ".jtao/runtime.go", strings.Repeat("pass\n", 401))

	for _, changed := range []bool{false, true} {
		r := check(t, root, Options{Changed: changed, Strict: true}, "FAIL")
		if len(r.Findings) != 1 || r.Findings[0].Path != ".jtao/tracked.go" {
			t.Fatalf("staged changed=%v: want only .jtao/tracked.go, got %+v", changed, r.Findings)
		}
	}

	// Commit .jtao/tracked.go, modify it in the worktree, and verify both full and --changed still catch it.
	runGit(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "track jtao file")
	put(t, root, ".jtao/tracked.go", strings.Repeat("pass\n", 402))
	for _, changed := range []bool{false, true} {
		r := check(t, root, Options{Changed: changed, Strict: true}, "FAIL")
		if len(r.Findings) != 1 || r.Findings[0].Path != ".jtao/tracked.go" || r.Findings[0].Actual != 402 {
			t.Fatalf("modified changed=%v: want .jtao/tracked.go (402), got %+v", changed, r.Findings)
		}
	}
}
