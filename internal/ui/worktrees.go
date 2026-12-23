package ui

import (
	"net/http"
	"slices"

	"github.com/JacobZyy/jtao/internal/scheduler"
)

func (s *Server) handleWorktreeHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, 405, "GET required")
		return
	}
	roots, err := s.worktreeRoots()
	if err != nil {
		writeJSONError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, s.health.Snapshot(roots))
}

type worktreePruneRequest struct {
	WorkspacePath string `json:"workspacePath"`
	AllWorkspaces *bool  `json:"allWorkspaces"`
	DryRun        bool   `json:"dryRun"`
	StripStale    bool   `json:"stripStale"`
}

func (s *Server) handleWorktreePrune(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, 405, "POST required")
		return
	}
	var req *worktreePruneRequest
	if err := decodeStrictJSONBody(r, &req); err != nil {
		writeJSONError(w, 400, err.Error())
		return
	}
	if req == nil || (req.WorkspacePath != "" && req.AllWorkspaces != nil && *req.AllWorkspaces) {
		writeJSONError(w, 400, "expected a prune object with at most one scope")
		return
	}
	roots, err := s.worktreeRoots()
	if err != nil {
		writeJSONError(w, 500, err.Error())
		return
	}
	if req.WorkspacePath != "" {
		if !slices.Contains(roots, req.WorkspacePath) {
			writeJSONError(w, 400, "unknown workspace")
			return
		}
		roots = []string{req.WorkspacePath}
	} else if (req.AllWorkspaces != nil && !*req.AllWorkspaces) || (req.AllWorkspaces == nil && !req.DryRun) {
		writeJSONError(w, 400, "specify workspacePath or allWorkspaces=true to prune")
		return
	}
	result, err := scheduler.SweepAllWorkspaces(r.Context(), s.Workflow, roots, req.DryRun, req.StripStale)
	s.health.Invalidate()
	if err != nil {
		writeJSON(w, 500, result)
		return
	}
	writeJSON(w, 200, result)
}

func (s *Server) handleWorktreeForceRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, 405, "POST required")
		return
	}
	var q *scheduler.ForceRemoveRequest
	if err := decodeStrictJSONBody(r, &q); err != nil || q == nil {
		writeJSONError(w, 400, "expected one valid force-remove request")
		return
	}
	roots, err := s.worktreeRoots()
	if err != nil {
		writeJSONError(w, 500, err.Error())
		return
	}
	result, err := scheduler.ForceRemoveWorktree(r.Context(), s.Workflow, roots, *q)
	s.health.Invalidate()
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"code": err.Error(), "error": "Worktree removal refused (" + err.Error() + ")"})
		return
	}
	writeJSON(w, 200, result)
}
