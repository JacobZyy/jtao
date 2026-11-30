package ui

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/JacobZyy/jtao/internal/runner"
	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/workflow"
)

const (
	defaultPollInterval      = 2 * time.Second
	defaultKeepaliveInterval = 20 * time.Second
)

//go:embed all:web
var webAssets embed.FS

// StopRequest pauses an active background run for a WorkItem.
type StopRequest struct {
	WorkspacePath string `json:"workspacePath"`
	WorkItemID    string `json:"workItemId"`
	RunID         string `json:"runId,omitempty"`
	Reason        string `json:"reason,omitempty"`
	Immediate     *bool  `json:"immediate,omitempty"`
}

// ResumeRequest resumes a paused or blocked Solo/Team run for a WorkItem.
type ResumeRequest struct {
	WorkspacePath string `json:"workspacePath"`
	WorkItemID    string `json:"workItemId"`
	RunID         string `json:"runId,omitempty"`
	Force         bool   `json:"force,omitempty"`
}

// StartRequest starts a background Solo run for an idle WorkItem.
type StartRequest struct {
	WorkspacePath string `json:"workspacePath"`
	WorkItemID    string `json:"workItemId"`
	Provider      string `json:"provider,omitempty"`
}

// CancelRequest terminates a WorkItem into its final cancelled state and stops any running worker.
type CancelRequest struct {
	WorkspacePath string `json:"workspacePath"`
	WorkItemID    string `json:"workItemId"`
	RunID         string `json:"runId,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// PushRequest pushes the primary (main) worktree branch for a workspace.
type PushRequest struct {
	WorkspacePath string `json:"workspacePath"`
	WorkItemID    string `json:"workItemId,omitempty"`
}

// ScanRequest discovers existing .jtao/workflow/workflow.db repositories under RootDir.
type ScanRequest struct {
	RootDir  string `json:"rootDir"`
	MaxDepth int    `json:"maxDepth,omitempty"`
}

// ScanResponse reports discovered repositories from a workspace scan.
type ScanResponse struct {
	Discovered int      `json:"discovered"`
	Workspaces []string `json:"workspaces"`
}

// Server serves the embedded WorkItem progress overview UI, SSE stream, and local control APIs.
type Server struct {
	Workflow          *workflow.SQLiteService
	BinaryPath        string
	ExtraWorkspaces   []string
	PollInterval      time.Duration
	KeepaliveInterval time.Duration
	ResolveWorkspaces func() ([]string, error)
	StopFunc          func(ctx context.Context, req StopRequest) (*scheduler.StopRunResult, error)
	ResumeFunc        func(ctx context.Context, req ResumeRequest) (scheduler.BackgroundStartResult, error)
	StartFunc         func(ctx context.Context, req StartRequest) (scheduler.BackgroundStartResult, error)
	CancelFunc        func(ctx context.Context, req CancelRequest) (*scheduler.CancelWorkItemResult, error)
	PushFunc          func(ctx context.Context, req PushRequest) (runner.PushWorktreeResult, error)
	ScanFunc          func(rootDir string, maxDepth int) ([]string, error)
}

// Handler constructs the HTTP handler for the embedded Web H5 UI and JSON/SSE APIs.
func (s *Server) Handler() http.Handler {
	sub, err := fs.Sub(webAssets, "web")
	if err != nil {
		panic(fmt.Sprintf("embed web assets: %v", err))
	}
	fileServer := http.FileServer(http.FS(sub))

	mux := http.NewServeMux()
	mux.HandleFunc("/api/overview", s.handleOverview)
	mux.HandleFunc("/api/events", s.handleEvents)
	mux.HandleFunc("/api/workitems/stop", s.handleStop)
	mux.HandleFunc("/api/workitems/resume", s.handleResume)
	mux.HandleFunc("/api/workitems/start", s.handleStart)
	mux.HandleFunc("/api/workitems/cancel", s.handleCancel)
	mux.HandleFunc("/api/workitems/push", s.handlePush)
	mux.HandleFunc("/api/workspaces/scan", s.handleScan)
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		fileServer.ServeHTTP(w, r)
	}))
	return withLoopbackCORS(mux)
}

func (s *Server) snapshot(ctx context.Context) (OverviewSnapshot, error) {
	resolve := s.ResolveWorkspaces
	if resolve == nil {
		resolve = workflow.ListRegisteredWorkspaces
	}
	registered, err := resolve()
	if err != nil {
		return OverviewSnapshot{}, err
	}
	all := make([]string, 0, len(registered)+len(s.ExtraWorkspaces))
	all = append(all, registered...)
	all = append(all, s.ExtraWorkspaces...)
	return CollectOverview(ctx, s.Workflow, all), nil
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	snap, err := s.snapshot(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req StopRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.WorkspacePath) == "" || strings.TrimSpace(req.WorkItemID) == "" {
		writeJSONError(w, http.StatusBadRequest, "workspacePath and workItemId are required")
		return
	}
	immediate := true
	if req.Immediate != nil {
		immediate = *req.Immediate
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "ui-pause"
	}

	var res *scheduler.StopRunResult
	var err error
	if s.StopFunc != nil {
		res, err = s.StopFunc(r.Context(), req)
	} else {
		res, err = scheduler.RequestStop(r.Context(), s.Workflow, req.WorkspacePath, req.RunID, req.WorkItemID, reason, immediate)
	}
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req ResumeRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.WorkspacePath) == "" || strings.TrimSpace(req.WorkItemID) == "" {
		writeJSONError(w, http.StatusBadRequest, "workspacePath and workItemId are required")
		return
	}

	var res scheduler.BackgroundStartResult
	var err error
	if s.ResumeFunc != nil {
		res, err = s.ResumeFunc(r.Context(), req)
	} else {
		res, err = scheduler.ResumeBackgroundRun(r.Context(), s.Workflow, scheduler.BackgroundResumeInput{
			WorkspaceRoot: req.WorkspacePath,
			WorkItemID:    req.WorkItemID,
			RunID:         req.RunID,
			Force:         req.Force,
			BinaryPath:    s.BinaryPath,
		})
	}
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req StartRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.WorkspacePath) == "" || strings.TrimSpace(req.WorkItemID) == "" {
		writeJSONError(w, http.StatusBadRequest, "workspacePath and workItemId are required")
		return
	}

	var res scheduler.BackgroundStartResult
	var err error
	if s.StartFunc != nil {
		res, err = s.StartFunc(r.Context(), req)
	} else {
		res, err = scheduler.StartBackgroundSolo(r.Context(), s.Workflow, scheduler.BackgroundSoloInput{
			WorkspaceRoot: req.WorkspacePath,
			WorkItemID:    req.WorkItemID,
			Provider:      req.Provider,
			BinaryPath:    s.BinaryPath,
		})
	}
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req CancelRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.WorkspacePath) == "" || strings.TrimSpace(req.WorkItemID) == "" {
		writeJSONError(w, http.StatusBadRequest, "workspacePath and workItemId are required")
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "ui-cancelled"
	}

	var res *scheduler.CancelWorkItemResult
	var err error
	if s.CancelFunc != nil {
		res, err = s.CancelFunc(r.Context(), req)
	} else {
		res, err = scheduler.CancelWorkItem(r.Context(), s.Workflow, req.WorkspacePath, req.WorkItemID, req.RunID, reason)
	}
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handlePush(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req PushRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.WorkspacePath) == "" {
		writeJSONError(w, http.StatusBadRequest, "workspacePath is required")
		return
	}

	var res runner.PushWorktreeResult
	var err error
	if s.PushFunc != nil {
		res, err = s.PushFunc(r.Context(), req)
	} else {
		res, err = runner.PushPrimaryWorktree(r.Context(), req.WorkspacePath)
	}
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req ScanRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rootDir := expandHomePath(req.RootDir)
	if rootDir == "" {
		writeJSONError(w, http.StatusBadRequest, "rootDir is required")
		return
	}

	scanFn := s.ScanFunc
	if scanFn == nil {
		scanFn = workflow.ScanWorkspaces
	}
	found, err := scanFn(rootDir, req.MaxDepth)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if found == nil {
		found = []string{}
	}
	writeJSON(w, http.StatusOK, ScanResponse{
		Discovered: len(found),
		Workspaces: found,
	})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	pollInterval := s.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	keepaliveInterval := s.KeepaliveInterval
	if keepaliveInterval <= 0 {
		keepaliveInterval = defaultKeepaliveInterval
	}

	lastDigest := ""
	emit := func(force bool) bool {
		snap, err := s.snapshot(r.Context())
		if err != nil {
			return false
		}
		digest, payload, err := marshalAndDigest(snap)
		if err != nil {
			return false
		}
		if !force && digest == lastDigest {
			return false
		}
		lastDigest = digest
		_, writeErr := fmt.Fprintf(w, "event: overview\ndata: %s\n\n", payload)
		if writeErr != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	emit(true)

	pollTicker := time.NewTicker(pollInterval)
	defer pollTicker.Stop()
	keepaliveTicker := time.NewTicker(keepaliveInterval)
	defer keepaliveTicker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-pollTicker.C:
			emit(false)
		case <-keepaliveTicker.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func withLoopbackCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && isAllowedLocalOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isAllowedLocalOrigin(rawOrigin string) bool {
	u, err := url.Parse(rawOrigin)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	switch strings.ToLower(u.Scheme) {
	case "tauri":
		return host == "localhost"
	case "http", "https":
		return host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "tauri.localhost"
	default:
		return false
	}
}

func decodeJSONBody(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func expandHomePath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if trimmed == "~" {
				return home
			}
			return filepath.Join(home, trimmed[2:])
		}
	}
	return trimmed
}

// marshalAndDigest returns a content digest ignoring GeneratedAt so unchanged polls do not emit noise.
func marshalAndDigest(snap OverviewSnapshot) (string, []byte, error) {
	payload, err := json.Marshal(snap)
	if err != nil {
		return "", nil, err
	}
	stable := snap
	stable.GeneratedAt = ""
	stableBytes, err := json.Marshal(stable)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(stableBytes)
	return hex.EncodeToString(sum[:]), payload, nil
}
