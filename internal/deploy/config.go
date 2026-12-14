// Package deploy inspects configured local installations and runs explicit
// install and restart requests. Only commands from the local config are run.
package deploy

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/JacobZyy/jtao/internal/configfile"
)

const (
	targetsKey = "deployTargets"

	StrategySymlink = "symlink_commit_dir"
	StrategyBinary  = "binary_mtime"
	StrategyCommand = "command"

	RestartNone      = "none"
	RestartJtaoSelf  = "jtao_self"
	RestartT3Bridge  = "t3_bridge"
	RestartCommand   = "command"
	RestartManualApp = "manual_app"
)

type DeployTargetConfig struct {
	ID            string        `json:"id"`
	Label         string        `json:"label"`
	WorkspacePath string        `json:"workspacePath"`
	Kind          string        `json:"kind"`
	Detect        DetectConfig  `json:"detect"`
	Actions       ActionsConfig `json:"actions"`
}

type DetectConfig struct {
	Strategy     string `json:"strategy"`
	Path         string `json:"path"`
	Command      string `json:"command"`
	ProcessMatch string `json:"processMatch"`
}

type ActionsConfig struct {
	InstallCommand string `json:"installCommand"`
	RestartMode    string `json:"restartMode"`
	RestartCommand string `json:"restartCommand"`
	TimeoutSec     int    `json:"timeoutSec"`
}

var (
	ErrInvalidTarget = errors.New("invalid deploy target")
	targetIDPattern  = regexp.MustCompile(`^[\p{L}\p{N}_][\p{L}\p{N}_.-]*$`)
)

func invalidCommand(command string) bool {
	return command != "" && (strings.TrimSpace(command) == "" || strings.ContainsRune(command, 0))
}

func (t DeployTargetConfig) validate() error {
	switch {
	case !targetIDPattern.MatchString(t.ID):
		return fmt.Errorf("invalid target id %q", t.ID)
	case strings.TrimSpace(t.WorkspacePath) == "":
		return fmt.Errorf("workspacePath is required")
	case strings.ContainsAny(t.WorkspacePath, "\x00\r\n") || strings.TrimSpace(t.WorkspacePath) != t.WorkspacePath:
		return fmt.Errorf("invalid workspacePath")
	case strings.ContainsAny(t.Detect.Path, "\x00\r\n") || strings.TrimSpace(t.Detect.Path) != t.Detect.Path:
		return fmt.Errorf("invalid detect.path")
	case invalidCommand(t.Detect.Command):
		return fmt.Errorf("invalid detect.command")
	case invalidCommand(t.Actions.InstallCommand):
		return fmt.Errorf("invalid installCommand")
	case invalidCommand(t.Actions.RestartCommand):
		return fmt.Errorf("invalid restartCommand")
	case t.Kind != "app" && t.Kind != "binary" && t.Kind != "service":
		return fmt.Errorf("invalid kind %q", t.Kind)
	case t.Actions.TimeoutSec < 0 || int64(t.Actions.TimeoutSec) > math.MaxInt64/int64(time.Second):
		return fmt.Errorf("invalid timeoutSec %d", t.Actions.TimeoutSec)
	}
	switch t.Detect.Strategy {
	case StrategySymlink, StrategyBinary:
		if t.Detect.Path == "" {
			return fmt.Errorf("detect.path is required for %s", t.Detect.Strategy)
		}
	case StrategyCommand:
		if t.Detect.Command == "" {
			return fmt.Errorf("detect.command is required")
		}
	default:
		return fmt.Errorf("invalid detect strategy %q", t.Detect.Strategy)
	}
	switch t.Actions.RestartMode {
	case "", RestartNone, RestartJtaoSelf, RestartT3Bridge, RestartManualApp:
	case RestartCommand:
		if t.Actions.RestartCommand == "" {
			return fmt.Errorf("restartCommand is required")
		}
	default:
		return fmt.Errorf("invalid restartMode %q", t.Actions.RestartMode)
	}
	return nil
}

func validateTargets(targets []DeployTargetConfig) error {
	seen := make(map[string]bool, len(targets))
	for i, t := range targets {
		if err := t.validate(); err != nil {
			return fmt.Errorf("%s[%d] %q: %w", targetsKey, i, t.ID, err)
		}
		if seen[t.ID] {
			return fmt.Errorf("duplicate deploy target id %q", t.ID)
		}
		seen[t.ID] = true
	}
	return nil
}

// LoadTargets returns the ordered deployTargets array. Reads never create files.
func LoadTargets() ([]DeployTargetConfig, error) {
	path, err := configfile.ResolvePath()
	if err != nil {
		return nil, err
	}
	document, err := configfile.Read(path)
	if err != nil {
		return nil, err
	}
	var targets []DeployTargetConfig
	if data := document[targetsKey]; data != nil {
		if err := json.Unmarshal(data, &targets); err != nil {
			return nil, fmt.Errorf("parse %s in %s: %w", targetsKey, path, err)
		}
	}
	if targets == nil {
		return []DeployTargetConfig{}, nil
	}
	if err := validateTargets(targets); err != nil {
		return nil, err
	}
	return targets, nil
}

// SaveTargets replaces the ordered list, retaining unknown fields by target ID
// even when a caller reorders targets or removes a known optional setting.
func SaveTargets(targets []DeployTargetConfig) error {
	if err := validateTargets(targets); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidTarget, err)
	}
	path, err := configfile.ResolvePath()
	if err != nil {
		return err
	}
	lock, err := configfile.Lock(path)
	if err != nil {
		return err
	}
	defer lock.Close()

	document, err := configfile.Read(path)
	if err != nil {
		return err
	}
	var old []json.RawMessage
	if data := document[targetsKey]; data != nil {
		if err := json.Unmarshal(data, &old); err != nil {
			return fmt.Errorf("parse %s: %w", targetsKey, err)
		}
	}
	byID := make(map[string]json.RawMessage, len(old))
	for _, raw := range old {
		var target DeployTargetConfig
		if err := json.Unmarshal(raw, &target); err != nil {
			return fmt.Errorf("parse deploy target: %w", err)
		}
		byID[target.ID] = raw
	}
	updated := make([]json.RawMessage, len(targets))
	for i, t := range targets {
		updated[i], err = mergeTarget(byID[t.ID], t)
		if err != nil {
			return fmt.Errorf("update deploy target %q: %w", t.ID, err)
		}
	}
	document[targetsKey], err = json.Marshal(updated)
	if err != nil {
		return err
	}
	return configfile.WriteAtomic(path, document)
}

func mergeTarget(previous json.RawMessage, t DeployTargetConfig) (json.RawMessage, error) {
	fields, err := configfile.DecodeObject(previous)
	if err != nil {
		return nil, err
	}
	detect, err := configfile.MergeFields(fields["detect"], t.Detect)
	if err != nil {
		return nil, err
	}
	actions, err := configfile.MergeFields(fields["actions"], t.Actions)
	if err != nil {
		return nil, err
	}
	return configfile.MergeFields(previous, struct {
		DeployTargetConfig
		Detect  json.RawMessage `json:"detect"`
		Actions json.RawMessage `json:"actions"`
	}{t, detect, actions})
}

func expandHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~")), nil
}

// Resolve a copy for execution, keeping the user's portable paths in config.
func (t DeployTargetConfig) resolved() (DeployTargetConfig, error) {
	var err error
	t.WorkspacePath, err = expandHome(t.WorkspacePath)
	if err != nil {
		return t, err
	}
	t.WorkspacePath, err = filepath.Abs(t.WorkspacePath)
	if err != nil {
		return t, err
	}
	t.Detect.Path, err = expandHome(t.Detect.Path)
	if err != nil {
		return t, err
	}
	if t.Detect.Path != "" && !filepath.IsAbs(t.Detect.Path) {
		t.Detect.Path = filepath.Join(t.WorkspacePath, t.Detect.Path)
	}
	t.Detect.ProcessMatch, err = expandHome(strings.TrimSpace(t.Detect.ProcessMatch))
	return t, err
}
