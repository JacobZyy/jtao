package retro

import (
	"github.com/JacobZyy/jtao/internal/workflow"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadOnlyRetro(t *testing.T) {
	t.Setenv("JTAO_STATE_DIR", "")
	ws := t.TempDir()
	ctx := t.Context()
	report, err := Analyze(ctx, ws)
	if err != nil || len(report) != 7 {
		t.Fatal(report, err)
	}
	if _, err = os.Stat(filepath.Join(ws, ".jtao")); !os.IsNotExist(err) {
		t.Fatal("created state")
	}
	wf := workflow.NewService()
	_, err = wf.RecordReceipt(ctx, ws, workflow.ExecutionReceipt{ID: "bad", Cwd: ws, Command: "jtao", Args: []string{"standards", "check"}, ExitCode: 1, OutputExcerpt: "FAIL\nVIOLATION fileLines"})
	if err != nil {
		t.Fatal(err)
	}
	report, err = Analyze(ctx, ws)
	if err != nil || !strings.Contains(report[2].Evidence, "receipt:bad") {
		t.Fatal(report, err)
	}
	if err = wf.Close(); err != nil {
		t.Fatal(err)
	}
	dir, _ := workflow.ResolveWorkflowDir(ws)
	path := filepath.Join(dir, "workflow.db")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	report, err = Analyze(ctx, ws)
	if err != nil || !strings.Contains(report[2].Evidence, "receipt:bad") || strings.Count(report.Text(), "\n") != 7 {
		t.Fatal(report, err)
	}
	after, err := os.Stat(path)
	if err != nil || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("database changed")
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err = os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Fatal("unexpected sidecar", suffix)
		}
	}
}
