package standards

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNamingStems(t *testing.T) {
	for _, file := range []string{"index.ts", "main.go", "README.md", "LICENSE", "Makefile", "Dockerfile", "SKILL.md", "AGENTS.md", "CLAUDE.md", "src/.bad_name.ts", "viteTool.config.mts", "foo-bar.config.dev.ts", "src/widget.js"} {
		for _, auto := range []bool{true, false} {
			if got := namingStyle(file, auto); got != "" {
				t.Errorf("%s: %s", file, got)
			}
		}
	}
	for file, want := range map[string]string{
		"src/getUser.test.ts": "camelCase", "foo-bar.spec.tsx": "kebab-case",
		"UserForm.browser.test.tsx": "PascalCase", "aType.d.ts": "camelCase", "bad_name_test.go": "invalid",
	} {
		if got := namingStyle(file, false); got != want || namingStyle(file, true) != "" {
			t.Errorf("%s: %s", file, got)
		}
	}
	for _, file := range []string{"bad_name.go", "Bad-name.ts", "two--parts.js", "a-.ts", "1word.ts", "a-bC.ts"} {
		if namingStyle(file, true) != "invalid" {
			t.Error(file)
		}
	}
}

func TestNamingAutoPriority(t *testing.T) {
	for _, tc := range []struct {
		files  string
		winner string
	}{
		{"UserList.ts get-user.ts getUser.ts", "getUser.ts"},
		{"UserList.ts get-user.ts", "get-user.ts"},
		{"getUser.ts get-user.ts UserList.ts UserCard.ts", "UserList.ts"},
		{"getUser.ts get-user.ts list-items.ts UserList.test.ts Card.spec.tsx Old.d.ts", "get-user.ts"},
	} {
		files := strings.Fields(tc.files)
		targets := map[string]bool{}
		for _, f := range files {
			targets[f] = true
		}
		got := namingCounts(files, targets, policy{})
		for f, n := range got {
			if (n == 0) != (namingStyle(f, true) == namingStyle(tc.winner, true)) {
				t.Errorf("%s: %v", tc.files, got)
			}
		}
		if _, ok := got[tc.winner]; !ok {
			t.Fatal(got)
		}
	}
}

const namingConfig = ".jtao/standards.json"

func TestNamingOptInAndFreeze(t *testing.T) {
	root := repo(t)
	put(t, root, "bad_name.ts", "")
	put(t, root, "legacy.tsx", "")
	put(t, root, "OldView.tsx", "")
	check(t, root, Options{Strict: true}, "PASS")
	put(t, root, namingConfig, `{"rules":{"fileNaming":{"style":"kebab-case","exempt":{"OldView.tsx":"vendor"}}}}`)
	check(t, root, Options{}, "STOCK")
	r := check(t, root, Options{Strict: true}, "FAIL")
	data, err := json.Marshal(r)
	if err != nil || len(r.Findings) != 1 || !strings.Contains(string(data), `"rule":"fileNaming","path":"bad_name.ts","actual":1,"budget":0,"limit":0,"status":"VIOLATION"`) || !strings.Contains(r.Text(), "fileNaming") {
		t.Fatal(string(data), err)
	}
	freeze := Options{Freeze: true}
	check(t, root, freeze, "FROZEN")
	r = check(t, root, Options{Strict: true}, "PASS")
	if len(r.Findings) != 1 || r.Findings[0].Status != "BASELINE" {
		t.Fatal(r)
	}
	if err := os.Remove(filepath.Join(root, "bad_name.ts")); err != nil {
		t.Fatal(err)
	}
	check(t, root, freeze, "FROZEN")
	put(t, root, "bad_name.ts", "")
	check(t, root, Options{}, "FAIL")
	check(t, root, freeze, "FROZEN")
	check(t, root, Options{}, "FAIL")
	put(t, root, namingConfig, `{"rules":{"fileNaming":{"budget":1}},"baselines":{}}`)
	check(t, root, Options{}, "PASS")
}

func TestNamingChangedUsesRepositoryVotes(t *testing.T) {
	root := t.TempDir()
	t.Setenv("GIT_DIR", filepath.Join(root, ".git"))
	t.Setenv("GIT_WORK_TREE", root)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(root, ".git", "index"))
	runGit(t, root, "init", "-q")
	for _, file := range []string{"OldView.ts", "MainView.ts", "legacyCode.ts"} {
		put(t, root, file, "")
	}
	runGit(t, root, "add", ".")
	runGit(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "fixture")
	put(t, root, namingConfig, `{"rules":{"fileNaming":{"style":"auto","exempt":{"other-name.ts":"vendor"}}},"exclude":["generated"] ,"baselines":{}}`)
	put(t, root, "other-name.ts", "")
	put(t, root, "generated/other-name.ts", "")
	put(t, root, "new-name.ts", "")
	r := check(t, root, Options{Changed: true}, "FAIL")
	if len(r.Findings) != 1 || r.Findings[0].Path != "new-name.ts" {
		t.Fatal(r)
	}
	runGit(t, root, "add", "new-name.ts")
	check(t, root, Options{Changed: true}, "FAIL")
}

func TestNamingValidation(t *testing.T) {
	root := t.TempDir()
	for _, rules := range []string{`"fileNaming":{"style":"snake_case"}`, `"fileNaming":{"style":""}`, `"fileLines":{"style":"auto"}`, `"fileNaming":{"exempt":{"bad.ts":" "}}`, `"fileNaming":{"budget":-1}`} {
		put(t, root, namingConfig, `{"rules":{`+rules+`}}`)
		if _, err := load(filepath.Join(root, namingConfig), false); err == nil {
			t.Error(rules)
		}
	}
}
