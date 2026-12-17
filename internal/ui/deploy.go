package ui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"github.com/JacobZyy/jtao/internal/deploy"
)

// Deploy configuration contains executable commands. CORS alone does not
// prevent a browser from posting a request to the local server.
func localDeploy(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && !isAllowedLocalOrigin(origin) {
			writeJSONError(w, http.StatusForbidden, "deploy requires a local origin")
			return
		}
		if _, tcp := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); tcp {
			client, _, _ := net.SplitHostPort(r.RemoteAddr)
			if !net.ParseIP(client).IsLoopback() || !isAllowedLocalOrigin("http://"+r.Host) {
				writeJSONError(w, http.StatusForbidden, "deploy requires a loopback connection")
				return
			}
		}
		next(w, r)
	}
}

// Accept exactly one document. In particular, an action cannot supply its
// own command, workspace or other overrides alongside the configured ID.
func decodeStrictJSONBody(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("expected one JSON document")
	}
	return nil
}

func (s *Server) handleDeployStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	targets, err := s.Deploy.Snapshot(r.Context(), 0)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deployTargets": targets})
}

func deployAction(start func(string) (deploy.DeployJob, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			TargetID string `json:"targetId"`
		}
		if err := decodeStrictJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		job, err := start(req.TargetID)
		if err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, deploy.ErrInvalidTarget), errors.Is(err, deploy.ErrActionUnavailable):
				status = http.StatusBadRequest
			case errors.Is(err, deploy.ErrTargetNotFound):
				status = http.StatusNotFound
			case errors.Is(err, deploy.ErrJobRunning):
				status = http.StatusConflict
			}
			writeJSONError(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, job)
	}
}

type deployConfig struct {
	DeployTargets []deploy.DeployTargetConfig `json:"deployTargets"`
}

func (s *Server) handleDeployConfig(w http.ResponseWriter, r *http.Request) {
	var cfg deployConfig
	var err error
	switch r.Method {
	case http.MethodGet:
		cfg.DeployTargets, err = deploy.LoadTargets()
	case http.MethodPost:
		if err := decodeStrictJSONBody(r, &cfg); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if cfg.DeployTargets == nil {
			writeJSONError(w, http.StatusBadRequest, "deployTargets must be an array")
			return
		}
		for i, target := range cfg.DeployTargets {
			// Relative artifact paths are resolved against the workspace. The
			// workspace itself must be unambiguous across UI and CLI processes.
			dir := expandHomePath(target.WorkspacePath)
			if !filepath.IsAbs(dir) {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("deployTargets[%d].workspacePath must be absolute or start with ~/", i))
				return
			}
			if info, err := os.Stat(dir); err != nil || !info.IsDir() {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("deployTargets[%d].workspacePath must be an existing directory", i))
				return
			}
		}
		err = deploy.SaveTargets(cfg.DeployTargets)
		if errors.Is(err, deploy.ErrInvalidTarget) {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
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
	writeJSON(w, http.StatusOK, cfg)
}
