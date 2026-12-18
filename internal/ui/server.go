package ui

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/JacobZyy/jtao/internal/deploy"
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

// ResumeRequest resumes a paused, blocked, or waiting Solo/Team run for a WorkItem.
type ResumeRequest struct {
	WorkspacePath      string `json:"workspacePath"`
	WorkItemID         string `json:"workItemId"`
	RunID              string `json:"runId,omitempty"`
	Force              bool   `json:"force,omitempty"`
	IgnoreDependencies bool   `json:"ignoreDependencies,omitempty"`
	IgnoreConcurrency  bool   `json:"ignoreConcurrency,omitempty"`
}

// StartRequest starts a background Solo run for an idle WorkItem.
type StartRequest struct {
	WorkspacePath      string `json:"workspacePath"`
	WorkItemID         string `json:"workItemId"`
	Provider           string `json:"provider,omitempty"`
	IgnoreDependencies bool   `json:"ignoreDependencies,omitempty"`
	IgnoreConcurrency  bool   `json:"ignoreConcurrency,omitempty"`
}

// ArchiveRequest archives or unarchives a terminal WorkItem.
type ArchiveRequest struct {
	WorkspacePath string `json:"workspacePath"`
	WorkItemID    string `json:"workItemId"`
	Archived      bool   `json:"archived"`
}

// WorkItemLogResponse returns the recent tail of a WorkItem's latest run log.
type WorkItemLogResponse struct {
	LogPath     string `json:"logPath,omitempty"`
	Content     string `json:"content"`
	ByteSize    int64  `json:"byteSize"`
	Truncated   bool   `json:"truncated"`
	LiveProcess bool   `json:"liveProcess"`
	UpdatedAt   string `json:"updatedAt,omitempty"`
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

// ConcurrencyConfigRequest updates run and verification limits or memory guard settings.
type ConcurrencyConfigRequest = scheduler.ConcurrencyConfigUpdate

// Server serves the embedded WorkItem progress overview UI, SSE stream, and local control APIs.
type Server struct {
	snapshots         snapshotCache
	health            runner.WorktreeHealthMonitor
	Workflow          *workflow.SQLiteService
	Deploy            deploy.Monitor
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
	ArchiveFunc       func(ctx context.Context, req ArchiveRequest) (workflow.WorkItemDetail, error)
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
	mux.HandleFunc("/api/worktrees/health", s.handleWorktreeHealth)
	mux.HandleFunc("/api/worktrees/prune", localDeploy(s.handleWorktreePrune))
	mux.HandleFunc("/api/overview", s.handleOverview)
	mux.HandleFunc("/api/events", s.handleEvents)
	mux.HandleFunc("/api/deploy/status", localDeploy(s.handleDeployStatus))
	mux.HandleFunc("/api/deploy/install", localDeploy(deployAction(s.Deploy.Jobs.Install)))
	mux.HandleFunc("/api/deploy/restart", localDeploy(deployAction(s.Deploy.Jobs.Restart)))
	mux.HandleFunc("/api/deploy/config", localDeploy(s.handleDeployConfig))
	mux.HandleFunc("/api/config/workspace-policy", localDeploy(s.handleWorkspacePolicy))
	mux.HandleFunc("/api/workitems/stop", s.handleStop)
	mux.HandleFunc("/api/workitems/resume", s.handleResume)
	mux.HandleFunc("/api/workitems/start", s.handleStart)
	mux.HandleFunc("/api/workitems/cancel", s.handleCancel)
	mux.HandleFunc("/api/workspaces/push", localDeploy(s.handleWorkspacePush))
	mux.HandleFunc("/api/workitems/mark-released", localDeploy(s.handleMarkReleased))
	mux.HandleFunc("/api/workitems/push", s.handlePush)
	mux.HandleFunc("/api/workitems/archive", s.handleArchive)
	mux.HandleFunc("/api/workitems/log", s.handleWorkItemLog)
	mux.HandleFunc("/api/workspaces/finish-action", localDeploy(s.handleFinishAction))
	mux.HandleFunc("/api/workspaces/scan", s.handleScan)
	mux.HandleFunc("/api/config/concurrency", s.handleConcurrencyConfig)
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		fileServer.ServeHTTP(w, r)
	}))
	return withLoopbackCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			defer s.snapshots.invalidate()
		}
		mux.ServeHTTP(w, r)
	}))
}

func (s *Server) snapshotWithOptions(ctx context.Context, opts OverviewOptions) (OverviewSnapshot, error) {
	all, err := s.worktreeRoots()
	if err != nil {
		return OverviewSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return OverviewSnapshot{}, err
	}
	opts.Deploy = &s.Deploy
	snap := CollectOverviewWithOptions(ctx, s.Workflow, all, opts)
	snap.WorktreeHealth = s.health.Snapshot(all)
	return snap, nil
}

func (s *Server) worktreeRoots() ([]string, error) {
	resolve := s.ResolveWorkspaces
	if resolve == nil {
		resolve = workflow.ListRegisteredWorkspaces
	}
	registered, err := resolve()
	if err != nil {
		return nil, err
	}

	all := make([]string, 0, len(registered)+len(s.ExtraWorkspaces))
	all = append(all, registered...)
	all = append(all, s.ExtraWorkspaces...)
	return normalizeUniquePaths(all), nil
}

func parseTruthyQueryParam(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	syncRemote := parseTruthyQueryParam(r.URL.Query().Get("syncRemote")) || parseTruthyQueryParam(r.URL.Query().Get("refresh"))
	opts := defaultOverviewOptions()
	if syncRemote {
		opts.RemoteSync.Force = true
		opts.RemoteSync.WaitBudget = forcedOverviewRemoteWait
	}
	snap, err := s.snapshot(r.Context(), opts, 0)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleWorkspacePolicy(w http.ResponseWriter, r *http.Request) {
	var policy scheduler.WorkspaceSettings
	var err error
	switch r.Method {
	case http.MethodGet:
		workspace := r.URL.Query().Get("workspace")
		if strings.TrimSpace(workspace) == "" {
			writeJSONError(w, http.StatusBadRequest, "workspace query parameter is required")
			return
		}
		policy, err = scheduler.ReadWorkspaceSettings(workspace)
	case http.MethodPost:
		var req struct {
			WorkspacePath string `json:"workspacePath"`
			scheduler.WorkspaceSettings
		}
		if err := decodeStrictJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if strings.TrimSpace(req.WorkspacePath) == "" {
			writeJSONError(w, http.StatusBadRequest, "workspacePath is required")
			return
		}
		if req.IsolationMode == "" && req.DeliveryMode == "" && req.FinishActions == nil && req.CompletionChecklist == nil {
			writeJSONError(w, http.StatusBadRequest, "provide at least one workspace setting")
			return
		}
		if _, err := workflow.NormalizeIsolationMode(req.IsolationMode); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if _, err := workflow.NormalizeDeliveryMode(req.DeliveryMode); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := req.ValidateFinishActions(); err != nil {
			writeJSONError(w, 400, err.Error())
			return
		}
		if _, err = scheduler.WriteWorkspaceSettings(req.WorkspacePath, req.WorkspaceSettings); err == nil {
			policy, err = scheduler.ReadWorkspaceSettings(req.WorkspacePath)
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, policy)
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
			WorkspaceRoot:      req.WorkspacePath,
			WorkItemID:         req.WorkItemID,
			RunID:              req.RunID,
			Force:              req.Force,
			IgnoreDependencies: req.IgnoreDependencies,
			IgnoreConcurrency:  req.IgnoreConcurrency,
			BinaryPath:         s.BinaryPath,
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
			WorkspaceRoot:      req.WorkspacePath,
			WorkItemID:         req.WorkItemID,
			Provider:           req.Provider,
			IgnoreDependencies: req.IgnoreDependencies,
			IgnoreConcurrency:  req.IgnoreConcurrency,
			BinaryPath:         s.BinaryPath,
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

func (s *Server) handleMarkReleased(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, 405, "POST required")
		return
	}
	var req struct {
		WorkspacePath string `json:"workspacePath"`
		WorkItemID    string `json:"workItemId"`
		PRURL         string `json:"prUrl,omitempty"`
	}
	if err := decodeStrictJSONBody(r, &req); err != nil {
		writeJSONError(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(req.WorkspacePath) == "" || strings.TrimSpace(req.WorkItemID) == "" {
		writeJSONError(w, 400, "workspacePath and workItemId are required")
		return
	}
	if s.Workflow == nil {
		writeJSONError(w, 503, "workflow unavailable")
		return
	}
	if err := s.Workflow.MarkWorkItemReleased(r.Context(), req.WorkspacePath, req.WorkItemID, req.PRURL); err != nil {
		writeJSONError(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"workItemId": req.WorkItemID, "deliveryState": string(workflow.DeliveryReleased)})
}

func (s *Server) handleWorkspacePush(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, 405, "POST required")
		return
	}
	var req struct {
		WorkspacePath string `json:"workspacePath"`
	}
	if err := decodeStrictJSONBody(r, &req); err != nil {
		writeJSONError(w, 400, err.Error())
		return
	}
	s.push(w, r, PushRequest{WorkspacePath: req.WorkspacePath})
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
	s.push(w, r, req)
}

func (s *Server) push(w http.ResponseWriter, r *http.Request, req PushRequest) {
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

func (s *Server) handleArchive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req ArchiveRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.WorkspacePath) == "" || strings.TrimSpace(req.WorkItemID) == "" {
		writeJSONError(w, http.StatusBadRequest, "workspacePath and workItemId are required")
		return
	}

	var res workflow.WorkItemDetail
	var err error
	if s.ArchiveFunc != nil {
		res, err = s.ArchiveFunc(r.Context(), req)
	} else {
		res, err = scheduler.ArchiveWorkItem(r.Context(), s.Workflow, req.WorkspacePath, req.WorkItemID, req.Archived)
	}
	if err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleWorkItemLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ws := strings.TrimSpace(r.URL.Query().Get("workspace"))
	wiID := strings.TrimSpace(r.URL.Query().Get("workItemId"))
	if ws == "" || wiID == "" {
		writeJSONError(w, http.StatusBadRequest, "workspace and workItemId query parameters are required")
		return
	}
	tailBytes := int64(32 * 1024)
	if rawTail := strings.TrimSpace(r.URL.Query().Get("tailBytes")); rawTail != "" {
		if parsed, err := strconv.ParseInt(rawTail, 10, 64); err == nil && parsed > 0 {
			if parsed > 256*1024 {
				parsed = 256 * 1024
			}
			tailBytes = parsed
		}
	}

	snap, err := scheduler.InspectRun(r.Context(), s.Workflow, ws, "", wiID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if snap == nil || strings.TrimSpace(snap.LogPath) == "" {
		writeJSON(w, http.StatusOK, WorkItemLogResponse{Content: ""})
		return
	}

	content, byteSize, truncated, modTime, readErr := readFileTail(snap.LogPath, tailBytes)
	if readErr != nil && !os.IsNotExist(readErr) {
		writeJSONError(w, http.StatusInternalServerError, readErr.Error())
		return
	}
	updatedAt := ""
	if !modTime.IsZero() {
		updatedAt = modTime.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, WorkItemLogResponse{
		LogPath:     snap.LogPath,
		Content:     content,
		ByteSize:    byteSize,
		Truncated:   truncated,
		LiveProcess: snap.LiveProcess,
		UpdatedAt:   updatedAt,
	})
}

func readFileTail(path string, maxBytes int64) (string, int64, bool, time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, false, time.Time{}, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", 0, false, time.Time{}, err
	}
	size := info.Size()
	if size == 0 {
		return "", 0, false, info.ModTime(), nil
	}
	offset := int64(0)
	truncated := false
	if size > maxBytes {
		offset = size - maxBytes
		truncated = true
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return "", size, false, info.ModTime(), err
		}
	}
	buf, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return "", size, truncated, info.ModTime(), err
	}
	return string(buf), size, truncated, info.ModTime(), nil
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

func (s *Server) handleConcurrencyConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, scheduler.InspectConcurrencyStatus(r.Context()))
	case http.MethodPost:
		var req ConcurrencyConfigRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := scheduler.UpdateConcurrencyConfig(req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, scheduler.InspectConcurrencyStatus(r.Context()))
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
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
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, ": connected\n\n"); err != nil {
		return
	}
	flusher.Flush()

	pollInterval := s.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	keepaliveInterval := s.KeepaliveInterval
	if keepaliveInterval <= 0 {
		keepaliveInterval = defaultKeepaliveInterval
	}

	lastDigest := ""
	sseOpts := defaultOverviewOptions()
	// Retry collection failures on the next poll, but stop on a broken stream.
	emit := func(force bool) error {
		snap, err := s.snapshot(r.Context(), sseOpts, min(pollInterval, defaultPollInterval))
		if err != nil {
			return nil
		}
		digest, payload, err := marshalAndDigest(snap)
		if err != nil || (!force && digest == lastDigest) {
			return nil
		}
		lastDigest = digest
		_, writeErr := fmt.Fprintf(w, "event: overview\ndata: %s\n\n", payload)
		if writeErr != nil {
			return writeErr
		}
		flusher.Flush()
		return nil
	}

	if err := emit(true); err != nil {
		return
	}

	pollTimer := time.NewTimer(pollInterval)
	defer pollTimer.Stop()
	keepaliveTicker := time.NewTicker(keepaliveInterval)
	defer keepaliveTicker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-pollTimer.C:
			if err := emit(false); err != nil {
				return
			}
			pollTimer.Reset(pollInterval)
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

func (s *Server) handleFinishAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req struct {
		Mode          *string `json:"mode,omitempty"`
		WorkspacePath string  `json:"workspacePath"`
		ActionID      string  `json:"actionId"`
		WorkItemID    string  `json:"workItemId,omitempty"`
	}
	// Only omission defaults to run. Explicit null or empty modes must fail closed.
	defaultMode := "run"
	req.Mode = &defaultMode
	if err := decodeStrictJSONBody(r, &req); err != nil {
		writeJSONError(w, 400, err.Error())
		return
	}
	if !filepath.IsAbs(req.WorkspacePath) || strings.TrimSpace(req.ActionID) == "" {
		writeJSONError(w, 400, "absolute workspacePath and actionId required")
		return
	}
	if req.Mode == nil || (*req.Mode != "run" && *req.Mode != "preview") {
		writeJSONError(w, 400, "mode must be run or preview")
		return
	}
	result, err := scheduler.RunFinishAction(r.Context(), s.Workflow, &s.Deploy.Jobs, req.WorkspacePath, req.ActionID, req.WorkItemID, *req.Mode)
	if err != nil {
		failure, ok := result.(scheduler.FinishCommandResult)
		if !ok {
			failure = scheduler.FinishCommandResult{ActionID: req.ActionID, Mode: *req.Mode, Error: err.Error()}
		}
		writeJSON(w, 409, failure)
		return
	}
	writeJSON(w, 200, result)
}
