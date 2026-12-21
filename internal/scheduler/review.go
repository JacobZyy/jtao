package scheduler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

// Direct runs share a baseline across resumes and Team retry runs.
func freezeBase(ctx context.Context, db *sql.DB, root, id string, wt *runner.WorktreeHandle) (string, error) {
	if wt != nil && wt.Enabled {
		return runner.ScopedTree(wt.Path, wt.InitialHead)
	}
	if !runner.IsGitRepo(root) {
		return "", nil
	}
	var tree string
	err := db.QueryRowContext(ctx, "SELECT base_tree FROM review_bases WHERE work_item_id=?", id).Scan(&tree)
	if err != sql.ErrNoRows {
		return tree, err
	}
	tree, err = runner.ScopedTree(root, "")
	if err != nil {
		return "", err
	}
	_, err = db.ExecContext(ctx, "INSERT INTO review_bases(work_item_id,base_tree) VALUES (?,?)", id, tree)
	return tree, err
}

type reviewScope struct {
	root, base, objective string
	contextRefs           []workflow.ContextRef
	writers               []runner.WorktreeHandle
	edges                 []workflow.TaskEdge
}

func (s reviewScope) current() (string, error) {
	if len(s.writers) > 0 {
		return runner.CombineWorktrees(s.root, s.base, s.writers)
	}
	return runner.ScopedTree(s.root, "")
}

func runReviewer(ctx context.Context, ag runner.AgentRunner, in runner.RunTurnInput, h *workflow.NodeHandoff) (runner.RunTurnResult, error) {
	in.SandboxMode = "read-only"
	in.SessionID = ""
	in.OutputSchema = reviewSchema
	in.Env = nil
	res, err := ag.RunTurn(ctx, in)
	if err != nil || res.Aborted || res.TimedOut || res.TreeAlive {
		h.ReviewVerdict = nil
		h.Status = "blocked"
		return res, err
	}
	v := &workflow.ReviewVerdict{}
	raw, err := json.Marshal(res.ParsedJSON)
	if err == nil {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		err = decoder.Decode(v)
	}
	if err == nil && v.TreeHash != "" && v.TreeHash != h.TreeHash {
		err = fmt.Errorf("review tree mismatch")
	}
	v.TreeHash = h.TreeHash
	if err == nil {
		err = v.Validate()
	}
	if res.ExitCode != 0 || res.TreeAlive || res.Error != "" {
		err = fmt.Errorf("reviewer did not exit cleanly (%d)", res.ExitCode)
	}
	if err != nil {
		h.ReviewVerdict = nil
		h.Status = "blocked"
		h.Summary = err.Error()
	} else {
		h.ReviewVerdict = v
		h.Summary = "Review: " + v.Verdict
		if v.Verdict != "pass" {
			for _, axis := range [][]workflow.ReviewFinding{v.Standards, v.Spec} {
				for _, finding := range axis {
					if finding.Severity == "hard" {
						h.Summary += fmt.Sprintf("\n%s: %s — %s", finding.Location, finding.Evidence, finding.Fix)
					}
				}
			}
			h.Status = "blocked"
		}
	}
	outcome := "success"
	if h.Status != "pass" {
		outcome = "blocked"
		h.Blockers = []string{h.Summary}
	}
	res.ParsedJSON = map[string]any{"outcome": outcome, "summary": h.Summary, "selfReport": map[string]any{"progressMade": true}}
	return res, nil
}

// Collect ancestors before launching the worker, while completed is still
// owned exclusively by the scheduling loop.
func (s reviewScope) ancestors(id string, deps map[string][]string, nodes []workflow.TaskNode, completed map[string]TeamNodeRun) (reviewScope, []workflow.TaskNode) {
	seen := map[string]bool{}
	var visit func(string)
	visit = func(id string) {
		for _, dep := range deps[id] {
			if !seen[dep] {
				seen[dep] = true
				visit(dep)
			}
		}
	}
	visit(id)
	var upstream []workflow.TaskNode
	for _, n := range nodes {
		if !seen[n.ID] {
			continue
		}
		r := completed[n.ID]
		if r.Worktree != nil && r.Worktree.Path != "" {
			s.writers = append(s.writers, *r.Worktree)
		}
		n.Handoff = r.Handoff
		n.Status = workflow.NodeStatus(r.Status)
		if r.Handoff != nil && r.Handoff.Status == "skipped" {
			n.Status = workflow.NodeSkipped
		}
		upstream = append(upstream, n)
	}
	return s, upstream
}

func reviewFeedback(v *workflow.ReviewVerdict) string {
	data, _ := json.Marshal(v)
	return string(data)
}
