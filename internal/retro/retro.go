// Package retro reads historical evidence without initializing workflow state.
package retro

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/JacobZyy/jtao/internal/workflow"
)

type Proposal struct {
	Category string `json:"category"`
	Evidence string `json:"evidence"`
	Action   string `json:"proposal"`
}
type Report []Proposal

func (r Report) Text() string {
	var b strings.Builder
	w := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "Category\tEvidence\tProposal")
	for _, p := range r {
		fmt.Fprintf(w, "%s\t%s\t%s\n", p.Category, p.Evidence, p.Action)
	}
	w.Flush()
	return strings.TrimSpace(b.String())
}

func Analyze(ctx context.Context, ws string) (Report, error) {
	dir, err := workflow.ResolveWorkflowDir(ws)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "workflow.db")
	var db *sql.DB
	if _, err = os.Stat(path); err == nil {
		// Avoid creating WAL sidecars on a closed database. A live WAL needs
		// its shared index so recent commits are visible to the reader.
		query := "mode=ro&immutable=1"
		if info, e := os.Stat(path + "-wal"); e == nil && info.Size() > 0 {
			if _, err = os.Stat(path + "-shm"); err != nil {
				return nil, err
			}
			query = "mode=ro"
		}
		u := url.URL{Scheme: "file", Path: path, RawQuery: query}
		db, err = sql.Open("sqlite", u.String())
		if err != nil {
			return nil, err
		}
		defer db.Close()
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	var report Report
	for _, q := range []struct{ category, sql, action string }{
		{"Command repairs", "SELECT failed_receipt_id AS ref FROM command_repairs", "Use the repaired invocation in verify_spec."},
		{"Repeated retries", "SELECT work_item_id||'/'||id AS ref FROM task_nodes WHERE retry_count>=2", "Split retry-heavy nodes and clarify acceptance."},
		{"Standards", "SELECT id AS ref FROM execution_receipts WHERE output_excerpt LIKE '%VIOLATION %' OR (args_json LIKE '%\"standards\",\"check\"%' AND exit_code=1)", "Fix violations before tightening frozen budgets."},
		{"Command failures", "SELECT id AS ref FROM execution_receipts WHERE failure_kind='business' AND exit_code<>0", "Reproduce failing commands and add regression tests."},
		{"Timeouts", "SELECT id AS ref FROM execution_receipts WHERE timed_out=1", "Shard slow verification commands."},
		{"Review", `SELECT work_item_id||'/'||id AS ref FROM task_nodes
 WHERE json_valid(handoff_json) AND (
  json_extract(handoff_json,'$.reviewVerdict.verdict')='changes-requested'
  OR json_array_length(handoff_json,'$.rejectedTreeHashes')>0
 )`, "Move repeated review findings into acceptance checks."},
	} {
		p := Proposal{Category: q.category, Evidence: "no workflow.db", Action: "—"}
		if db != nil {
			var count int
			var sample string
			err = db.QueryRowContext(ctx, "SELECT count(*),coalesce(min(ref),'') FROM ("+q.sql+") AS evidence").Scan(&count, &sample)
			if err != nil {
				if !strings.Contains(err.Error(), "no such table") && !strings.Contains(err.Error(), "no such column") {
					return nil, err
				}
				p.Evidence = "history unavailable"
			} else {
				p.Evidence = fmt.Sprint(count)
				if count > 0 {
					p.Evidence += " (e.g. " + sample + ")"
					p.Action = q.action
				}
			}
		}
		report = append(report, p)
	}
	p := Proposal{Category: "Git reverts", Evidence: "git log unavailable", Action: "—"}
	cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", ws, "log", "-100", "--format=%h %s", "--no-notes")
	if out, e := cmd.Output(); e == nil {
		count, reverts := 0, 0
		var sample string
		for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
			hash, title, ok := strings.Cut(line, " ")
			if !ok {
				continue
			}
			count++
			if strings.HasPrefix(strings.ToLower(title), "revert") {
				reverts++
				sample = hash
			}
		}
		p.Evidence = fmt.Sprintf("%d/%d commits", reverts, count)
		if reverts > 0 {
			p.Evidence += " (e.g. " + sample + ")"
			p.Action = "Add a reproduction test for the reverted change."
		}
	}
	return append(report, p), ctx.Err()
}
