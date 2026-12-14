package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

type governanceAgent func(runner.RunTurnInput) map[string]any

func (governanceAgent) ID() string { return "codex" }
func (governanceAgent) CheckReadiness() runner.ReadinessCheck {
	return runner.ReadinessCheck{OK: true}
}
func (f governanceAgent) RunTurn(_ context.Context, in runner.RunTurnInput) (runner.RunTurnResult, error) {
	return runner.RunTurnResult{ParsedJSON: f(in)}, nil
}

func TestCommandRepairFollowUpOnBoard(t *testing.T) {
	ctx, ws := t.Context(), t.TempDir()
	wf := workflow.NewService()
	defer wf.Close()
	solo := scheduler.SoloService{Workflow: wf}
	team := scheduler.TeamService{Workflow: wf}
	// Only the model is stubbed. The wrapper, repair rerun, receipts, DAG
	// completion and overview all go through their normal production paths.
	script := `#!/bin/sh
if [ "$1" = "-o" ]; then
    echo "Cannot access central in offline mode"
    echo "$CI_TOKEN"
    exit 1
fi
test "$*" = "test -Dtest=$SELECTOR"
`
	if err := os.WriteFile(filepath.Join(ws, "mvnw"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := wf.DB(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	var followUp WorkItemProgress
	for i, id := range []string{"source-solo", "source-team"} {
		spec := workflow.VerifyCommandSpec{
			Command: "./mvnw", Args: []string{"-o", "test", "-Dtest=" + id},
			Env: map[string]string{"SELECTOR": id, "CI_TOKEN": "private-test-value"},
		}
		_, err := wf.CreateWorkItem(ctx, workflow.CreateWorkItemInput{
			WorkspaceRoot: ws, Title: id, SetActive: true,
			Nodes: []workflow.TaskNode{
				{ID: "check-" + id, NodeKind: workflow.NodeKindVerify, VerifySpec: &spec},
				{ID: "finish", Title: "Finish"},
			},
			Edges: []workflow.TaskEdge{{FromNodeID: "check-" + id, ToNodeID: "finish"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		agent := governanceAgent(func(in runner.RunTurnInput) map[string]any {
			if in.SandboxMode == "read-only" {
				return map[string]any{"diagnosis": "offline cache miss", "command": spec.Command, "args": spec.Args[1:], "addEnv": ""}
			}
			if strings.Contains(in.UserPrompt, "`finish`") {
				// No publication before the last node, including on recurrence.
				items, err := wf.ListWorkItems(ctx, ws, []workflow.WorkItemStatus{workflow.WorkActive}, 10)
				if err != nil || len(items) != i || i > 0 && items[0].Objective != followUp.Objective {
					t.Errorf("premature follow-up: %+v, %v", items, err)
				}
			}
			if i == 1 {
				return map[string]any{"status": "pass", "summary": "ready"}
			}
			return map[string]any{"outcome": "success", "summary": "ready", "evidenceRefs": []string{"file:mvnw"}}
		})
		if i == 0 {
			res, err := solo.Run(ctx, scheduler.SoloRunInput{WorkspaceRoot: ws, WorkItemID: id, RunnerOverride: agent})
			if err != nil || res.Run.Status != "done" || res.WorkItem.Status != workflow.WorkDone {
				t.Fatalf("solo: %+v, %v", res, err)
			}
		} else {
			res, err := team.Run(ctx, scheduler.TeamRunInput{WorkspaceRoot: ws, WorkItemID: id, RunnerOverride: agent})
			if err != nil || !res.OK || res.WorkItem.Status != workflow.WorkDone {
				t.Fatalf("team: %+v, %v", res, err)
			}
		}
		snap := CollectOverview(ctx, wf, []string{ws})
		if snap.Counts != (OverviewCounts{Total: i + 2, Idle: 1, Done: i + 1}) {
			t.Fatalf("unexpected board: %+v", snap.Items)
		}
		var card WorkItemProgress
		for _, item := range snap.Items {
			if item.OriginClient == workflow.CommandGovernanceOrigin {
				card = item
			}
		}
		if card.WorkItemStatus != workflow.WorkActive || card.State != StateIdle || card.LiveProcess ||
			card.RunID != "" || card.RunStatus != "" || card.OwnerPID != 0 || card.ActiveNodeID != "" ||
			len(card.Nodes) != 1 || card.Nodes[0].Status != workflow.NodePending || card.Nodes[0].Summary != card.Objective {
			t.Fatalf("not an idle, reviewable governance item: %+v", card)
		}
		if i > 0 && (card.ID != followUp.ID || !strings.HasPrefix(card.Objective, followUp.Objective+"\n\n复发记录")) {
			t.Fatalf("lost previous occurrence: %+v", card)
		}
		for _, want := range []string{"错因指纹", "项目脚本", "建议治本步骤", "Cannot access central in offline mode",
			"check-" + id, "- ./mvnw -o test -Dtest=" + id, "+ ./mvnw test -Dtest=" + id} {
			if !strings.Contains(card.Objective, want) {
				t.Errorf("missing %q in %s", want, card.Objective)
			}
		}
		if strings.Contains(card.Objective, "private-test-value") || strings.Count(card.Objective, "来源工单 ID") != i+1 {
			t.Fatalf("unsafe or duplicate occurrence: %s", card.Objective)
		}
		var runs, leases int
		if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM runs), (SELECT count(*) FROM run_leases)`).Scan(&runs, &leases); err != nil || runs != i+1 || leases != 0 {
			t.Fatalf("unexpected scheduler activity: runs=%d leases=%d err=%v", runs, leases, err)
		}
		followUp = card
	}

	// Simulate the explicit Start action with a synchronous test runner so
	// the test never launches a detached process or a real coding agent.
	srv := &Server{Workflow: wf, StartFunc: func(ctx context.Context, req StartRequest) (scheduler.BackgroundStartResult, error) {
		res, err := solo.Run(ctx, scheduler.SoloRunInput{
			WorkspaceRoot: req.WorkspacePath, WorkItemID: req.WorkItemID,
			RunnerOverride: governanceAgent(func(in runner.RunTurnInput) map[string]any {
				if !strings.Contains(in.UserPrompt, followUp.Objective) {
					t.Errorf("missing recurrence in manual task prompt: %s", in.UserPrompt)
				}
				return map[string]any{"outcome": "success", "summary": "fixed", "evidenceRefs": []string{"file:mvnw"}}
			}),
		})
		return scheduler.BackgroundStartResult{RunID: res.Run.ID, Status: res.Run.Status}, err
	}}
	body, err := json.Marshal(StartRequest{WorkspacePath: ws, WorkItemID: followUp.ID})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/workitems/start", strings.NewReader(string(body))))
	run, err := scheduler.LatestRun(ctx, wf, ws, "", followUp.ID)
	if rec.Code != http.StatusOK || err != nil || run == nil || run.Status != "done" {
		t.Fatalf("manual start: %s, %+v, %v", rec.Body, run, err)
	}
}
