package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/workflow"
)

type WorktreeSweepResult struct {
	Workspaces    []string `json:"workspaces"`
	FreedBytes    int64    `json:"freedBytes"`
	StrippedCount int      `json:"strippedCount"`
	Skipped       []string `json:"skipped"`
	stripStale    bool
	measure       bool
	DryRun        bool     `json:"dryRun"`
	Candidates    []string `json:"candidates"`
	Removed       int      `json:"removed"`
}

// ArchiveWorkItem discards leftovers only on an explicit terminal archive.
func ArchiveWorkItem(ctx context.Context, wf *workflow.SQLiteService, root, id string, archived bool) (workflow.WorkItemDetail, error) {
	item, err := wf.SetWorkItemArchived(ctx, root, id, archived)
	if err == nil && archived {
		err = CleanupWorkItemWorktrees(ctx, wf, root, item.ID, "archived")
	}
	return item, err
}

// Release first so a concurrent cancellation either observes an idle item or
// leaves the cleanup to this worker. The final worker write precedes both paths.
func releaseWorkerLease(lease *Lease, root, id string) {
	lease.Release()
	ctx := context.Background()
	var discard bool
	if err := lease.db.QueryRowContext(ctx, `SELECT status='cancelled' OR archived_at!='' FROM work_items WHERE id=?`, id).Scan(&discard); err == nil && discard {
		_ = cleanupItem(ctx, lease.db, root, id, "", &WorktreeSweepResult{})
	}
}

// CleanupWorkItemWorktrees rechecks terminal state under the same exclusive
// lease as Run/Resume. A caller-supplied reason alone never authorizes discard.
func CleanupWorkItemWorktrees(ctx context.Context, wf *workflow.SQLiteService, root, id, reason string) error {
	db, err := wf.DB(ctx, root)
	if err != nil {
		return err
	}
	return cleanupItem(ctx, db, root, id, reason, &WorktreeSweepResult{})
}

func cleanupItem(ctx context.Context, db *sql.DB, root, id, reason string, result *WorktreeSweepResult) error {
	key := "workitem:" + id
	deadline := time.Now().Add(2 * time.Second)
	for {
		live, err := loadLeaseByKey(ctx, db, key)
		if err != nil {
			return err
		}
		if live == nil || !live.Alive {
			break
		}
		if reason != "cancelled" || time.Now().After(deadline) {
			result.Skipped = append(result.Skipped, id+": active lease")
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !result.DryRun {
		lease, err := AcquireLease(ctx, db, key, newRunID("cleanup"))
		if err != nil {
			if live, _ := loadLeaseByKey(ctx, db, key); live != nil && live.Alive {
				return nil
			}
			return err
		}
		defer lease.Release()
	}
	rows, err := db.QueryContext(ctx, `SELECT r.id,r.mode,r.worktree_json,w.status,r.status,w.archived_at,w.delivery_state,w.delivery_ref
		FROM runs r JOIN work_items w ON w.id=r.work_item_id
		WHERE w.id=? AND r.worktree_json NOT IN ('','null') AND ((w.status IN ('done','cancelled')
		AND (w.status='cancelled' OR w.archived_at!='' OR r.status NOT IN ('blocked','failed','merge_pending','stopped'))) OR (? AND `+staleRunSQL+`))`, id, result.stripStale)
	if err != nil {
		return err
	}
	defer rows.Close()
	type record struct{ run, mode, raw, workStatus, runStatus, archived, state, ref string }
	var records []record
	for rows.Next() {
		var r record
		if err := rows.Scan(&r.run, &r.mode, &r.raw, &r.workStatus, &r.runStatus, &r.archived, &r.state, &r.ref); err != nil {
			return err
		}
		records = append(records, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, r := range records {
		opts := runner.WorktreeCleanupOptions{Status: r.workStatus, Discard: r.workStatus == "cancelled"}
		if r.archived != "" {
			opts.Status = "archived"
			opts.Discard = true
		} else if r.state == string(workflow.DeliveryReadyForRelease) {
			opts.DeliveryState = r.state
			opts.DeliveryRef = r.ref
		}
		handles := map[string]*runner.WorktreeHandle{}
		var payload any
		if r.mode == "team" {
			err = json.Unmarshal([]byte(r.raw), &handles)
			payload = handles
		} else {
			h := new(runner.WorktreeHandle)
			err = json.Unmarshal([]byte(r.raw), h)
			handles[""] = h
			payload = h
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("run %s: %w", r.run, err))
			continue
		}
		changed := false
		for node, h := range handles {
			owner := r.run
			if r.mode == "team" {
				owner += "-" + node
			}
			if h == nil || !h.Enabled || h.Path == "" {
				continue
			}
			path := h.WorkspacePath
			if path == "" {
				path = h.Path
			}
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
				if !result.DryRun && (h.OwnerRunID == "" || h.OwnerRunID == owner) {
					h.Path, h.WorkspacePath = "", ""
					changed = true
				}
				continue
			} else if err != nil {
				errs = append(errs, err)
				continue
			}
			if h.OwnerRunID != owner {
				result.Skipped = append(result.Skipped, h.Path+": owner mismatch")
				continue
			}
			strip := result.stripStale && !opts.Discard && (r.runStatus == "blocked" || r.runStatus == "failed" || r.runStatus == "stopped" || r.runStatus == "merge_pending")
			if !strip && !opts.Discard && !h.Integrated && opts.DeliveryRef == "" {
				result.Skipped = append(result.Skipped, h.Path+": undelivered")
				continue
			}
			result.Candidates = append(result.Candidates, h.Path)
			if result.DryRun {
				continue
			}
			var before int64
			if result.measure && filepath.IsAbs(h.Path) && filepath.Dir(h.Path) == h.WorkspacePath && strings.HasPrefix(filepath.Base(h.WorkspacePath), "jtao-wt-") {
				before, _ = runner.WorktreeSize(ctx, h.Path)
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			if strip {
				common, err := runner.ResolveGitCommonDir(root)
				other, otherErr := runner.ResolveGitCommonDir(h.Path)
				if err != nil || otherErr != nil || common != other {
					result.Skipped = append(result.Skipped, h.Path+": repository mismatch")
					continue
				}
				stripped, stripErr := runner.StripWorktreeArtifacts(*h)
				if stripErr != nil {
					result.Skipped = append(result.Skipped, h.Path+": "+stripErr.Error())
				}
				if len(stripped.StrippedArtifacts) > len(h.StrippedArtifacts) {
					result.StrippedCount++
					if after, err := runner.WorktreeSize(ctx, h.Path); err == nil {
						result.FreedBytes += max(0, before-after)
					}
					*h = stripped
					changed = true
				}
				continue
			}
			final, cleanupErr := (runner.WorktreeManager{}).FinalizeWithOptions(root, *h, opts)
			if cleanupErr != nil {
				errs = append(errs, fmt.Errorf("run %s: %w", r.run, cleanupErr))
			}
			if final.Path == "" {
				result.Removed++
				result.FreedBytes += before
			} else {
				result.Skipped = append(result.Skipped, h.Path+": "+final.CleanupReason)
			}
			*h = final
			changed = true
		}
		if changed {
			data, err := json.Marshal(payload)
			if err == nil {
				_, err = db.ExecContext(ctx, `UPDATE runs SET worktree_json=? WHERE id=? AND worktree_json=?`, string(data), r.run, r.raw)
			}
			if err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// SweepTerminalWorktrees only considers checkouts recorded in this workspace.
func SweepTerminalWorktrees(ctx context.Context, wf *workflow.SQLiteService, root string, dryRun bool) (WorktreeSweepResult, error) {
	return sweepWorkspace(ctx, wf, root, dryRun, false, false)
}

// Resumable runs retain their checkout. Only explicitly requested, idle
// checkouts older than a day may lose ignored build artifacts.
const staleRunSQL = `w.archived_at='' AND w.status IN ('blocked','merge_pending','active','approved','done')
 AND r.status IN ('blocked','failed','stopped','merge_pending')
 AND julianday(r.updated_at)<=julianday('now','-1 day')`

// SweepAllWorkspaces aggregates independent workspace sweeps. FreedBytes is
// an estimate of logical bytes removed, not a filesystem allocation delta.
func SweepAllWorkspaces(ctx context.Context, wf *workflow.SQLiteService, roots []string, dryRun, stripStale bool) (WorktreeSweepResult, error) {
	out := WorktreeSweepResult{DryRun: dryRun, Workspaces: []string{}, Candidates: []string{}, Skipped: []string{}}
	seen := map[string]bool{}
	var errs []error
	for _, root := range roots {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if strings.TrimSpace(root) == "" {
			continue
		}
		root = filepath.Clean(root)
		if seen[root] {
			continue
		}
		seen[root] = true
		res, err := sweepWorkspace(ctx, wf, root, dryRun, stripStale, true)
		out.Workspaces = append(out.Workspaces, res.Workspaces...)
		out.Candidates = append(out.Candidates, res.Candidates...)
		out.Removed += res.Removed
		out.StrippedCount += res.StrippedCount
		out.FreedBytes += res.FreedBytes
		out.Skipped = append(out.Skipped, res.Skipped...)
		if err != nil {
			out.Skipped = append(out.Skipped, root+": "+err.Error())
			errs = append(errs, fmt.Errorf("%s: %w", root, err))
		}
	}
	return out, errors.Join(errs...)
}

func sweepWorkspace(ctx context.Context, wf *workflow.SQLiteService, root string, dryRun, stripStale, measure bool) (WorktreeSweepResult, error) {
	result := WorktreeSweepResult{DryRun: dryRun, Candidates: []string{}, Skipped: []string{}, Workspaces: []string{root}, stripStale: stripStale, measure: measure}
	dir, err := workflow.ResolveWorkflowDir(root)
	if err != nil {
		return result, err
	}
	if _, err := os.Stat(filepath.Join(dir, "workflow.db")); err != nil {
		if os.IsNotExist(err) {
			result.Skipped = append(result.Skipped, root+": no workflow database")
			return result, nil
		}
		return result, err
	}
	db, err := wf.DB(ctx, root)
	if err != nil {
		return result, err
	}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT w.id FROM work_items w JOIN runs r ON r.work_item_id=w.id
		WHERE (w.status IN ('done','cancelled') OR (? AND `+staleRunSQL+`)) AND r.worktree_json NOT IN ('','null')
		AND json_valid(r.worktree_json) AND EXISTS (SELECT 1 FROM json_tree(r.worktree_json) WHERE key='path' AND value!='')`, stripStale)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return result, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	var errs []error
	for _, id := range ids {
		if err := cleanupItem(ctx, db, root, id, "", &result); err != nil {
			errs = append(errs, err)
		}
	}
	if !dryRun && runner.IsGitRepo(root) {
		if err := exec.CommandContext(ctx, "git", "-C", root, "worktree", "prune").Run(); err != nil {
			errs = append(errs, err)
		}
	}
	return result, errors.Join(errs...)
}

// Update just this node, leaving concurrent sibling preparations intact.
func saveTeamWorktree(ctx context.Context, db *sql.DB, run, node string, h *runner.WorktreeHandle) error {
	data, err := json.Marshal(map[string]*runner.WorktreeHandle{node: h})
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE runs SET worktree_json=json_patch(worktree_json,?) WHERE id=?`, string(data), run)
	return err
}
