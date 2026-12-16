package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/standards"
)

func TestStandardsCommand(t *testing.T) {
	dir := t.TempDir()
	run := func(fail bool, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		cmd := NewRootCmd()
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"standards", "check", "--workspace", dir}, args...))
		if err := cmd.Execute(); (err != nil) != fail {
			t.Fatalf("%v: %v %s", args, err, out.String())
		}
		return out.String()
	}
	if !strings.HasPrefix(run(false), "SKIP") {
		t.Fatal("expected SKIP")
	}
	for i := 0; i < 25; i++ {
		file := filepath.Join(dir, fmt.Sprintf("test %d.py", i))
		if err := os.WriteFile(file, []byte(strings.Repeat(fmt.Sprintf("x = %d\n", i), 401)), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%s %v", out, err)
		}
	}
	if out := run(false); !strings.HasPrefix(out, "STOCK") || strings.Count(out, "\n") > 20 || !strings.Contains(out, "--json") {
		t.Fatal(out)
	}
	var r standards.Report
	out := run(true, "--json", "--strict", "--changed")
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.Status != "FAIL" || len(r.Findings) != 26 {
		t.Fatal(out, err)
	}
	run(true, "--changed", "--freeze")
	run(false, "--config", "limits.json", "--freeze")
	if out := run(false, "--config", "limits.json"); !strings.HasPrefix(out, "PASS") {
		t.Fatal(out)
	}
}
