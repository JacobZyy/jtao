package configfile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ResolvePath returns the shared jtao config path.
func ResolvePath() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv("JTAO_CONFIG_PATH")); explicit != "" {
		return filepath.Abs(explicit)
	}
	dir, err := ResolveStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// ResolveStateDir returns the global state directory independently of any
// override for the location of config.json.
func ResolveStateDir() (string, error) {
	if stateDir := strings.TrimSpace(os.Getenv("JTAO_STATE_DIR")); stateDir != "" {
		abs, err := filepath.Abs(stateDir)
		if err != nil {
			return "", fmt.Errorf("resolve JTAO_STATE_DIR: %w", err)
		}
		return abs, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", fmt.Errorf("resolve home directory for config: %w", err)
	}
	return filepath.Join(home, ".jtao"), nil
}

// Read returns the shared config document, with a missing file treated as empty.
func Read(path string) (map[string]json.RawMessage, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read config: %w", err)
	}
	document, err := DecodeObject(data)
	if err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return document, nil
}

// DecodeObject decodes a config object while preserving fields unknown to the caller.
func DecodeObject(data []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if len(bytes.TrimSpace(data)) != 0 {
		if err := json.Unmarshal(data, &fields); err != nil {
			return nil, err
		}
	}
	if fields == nil {
		fields = make(map[string]json.RawMessage)
	}
	return fields, nil
}

const ExecutionKey = "execution"

// ExecutionConfig defines optional defaults for runner subprocesses.
type ExecutionConfig struct {
	NodeMaxOldSpaceMB      int               `json:"nodeMaxOldSpaceMB"`
	ChildEnv               map[string]string `json:"childEnv"`
	CodexDisableMcpServers []string          `json:"codexDisableMcpServers"`
}

// LoadExecutionConfig reads the execution section of the shared config.
func LoadExecutionConfig() (ExecutionConfig, error) {
	path, err := ResolvePath()
	if err != nil {
		return ExecutionConfig{}, err
	}
	document, err := Read(path)
	if err != nil {
		return ExecutionConfig{}, err
	}
	cfg, err := DecodeExecutionConfig(document[ExecutionKey])
	if err != nil {
		return ExecutionConfig{}, fmt.Errorf("parse execution in %s: %w", path, err)
	}
	return cfg, nil
}

// DecodeExecutionConfig reads and validates the execution section.
func DecodeExecutionConfig(data json.RawMessage) (ExecutionConfig, error) {
	var cfg ExecutionConfig
	if len(data) == 0 {
		return cfg, nil
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return ExecutionConfig{}, err
	}
	if cfg.NodeMaxOldSpaceMB < 0 {
		return ExecutionConfig{}, fmt.Errorf("nodeMaxOldSpaceMB must be >= 0")
	}
	for key, value := range cfg.ChildEnv {
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return ExecutionConfig{}, fmt.Errorf("invalid childEnv key %q", key)
		}
		if strings.ContainsRune(value, 0) {
			return ExecutionConfig{}, fmt.Errorf("childEnv value for %q contains a NUL byte", key)
		}
	}
	return cfg, nil
}
