package scheduler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/JacobZyy/jtao/internal/workflow"
)

const workspacePoliciesKey = "workspacePolicies"

// WorkspacePolicy stores the default isolation and delivery modes for a workspace.
type WorkspacePolicy struct {
	IsolationMode workflow.IsolationMode `json:"isolationMode"`
	DeliveryMode  workflow.DeliveryMode  `json:"deliveryMode"`
}

// ReadWorkspacePolicy returns the configured modes or the defaults for missing values.
func ReadWorkspacePolicy(workspaceRoot string) (WorkspacePolicy, error) {
	return ResolveWorkspacePolicy(workspaceRoot, WorkspacePolicy{})
}

// ResolveWorkspacePolicy uses the workspace defaults for modes omitted at creation.
func ResolveWorkspacePolicy(workspaceRoot string, override WorkspacePolicy) (WorkspacePolicy, error) {
	if override.IsolationMode != "" && override.DeliveryMode != "" {
		return override.normalized()
	}
	workspace, path, err := workspacePolicyLocation(workspaceRoot)
	if err != nil {
		return WorkspacePolicy{}, err
	}
	config, err := readPolicyConfig(path)
	if err != nil {
		return WorkspacePolicy{}, err
	}
	return config.resolvePolicy(workspace, override)
}

// WriteWorkspacePolicy updates the nonempty modes and returns the effective policy.
func WriteWorkspacePolicy(workspaceRoot string, update WorkspacePolicy) (WorkspacePolicy, error) {
	if update.IsolationMode == "" && update.DeliveryMode == "" {
		return WorkspacePolicy{}, fmt.Errorf("provide an isolation mode or delivery mode")
	}
	workspace, path, err := workspacePolicyLocation(workspaceRoot)
	if err != nil {
		return WorkspacePolicy{}, err
	}
	lock, err := lockConfigFile(path)
	if err != nil {
		return WorkspacePolicy{}, err
	}
	defer lock.Close()

	config, err := readPolicyConfig(path)
	if err != nil {
		return WorkspacePolicy{}, err
	}
	policy, err := config.resolvePolicy(workspace, update)
	if err != nil {
		return WorkspacePolicy{}, err
	}
	if err := config.writePolicy(path, workspace, policy); err != nil {
		return WorkspacePolicy{}, err
	}
	return policy, nil
}

func workspacePolicyLocation(workspaceRoot string) (string, string, error) {
	root := strings.TrimSpace(workspaceRoot)
	if root == "" {
		return "", "", fmt.Errorf("workspaceRoot is required")
	}
	workspace, err := filepath.Abs(root)
	if err != nil {
		return "", "", fmt.Errorf("resolve workspace root: %w", err)
	}
	path, err := ResolveConcurrencyConfigPath()
	if err != nil {
		return "", "", err
	}
	return workspace, path, nil
}

func lockConfigFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create config directory: %w", err)
	}
	// Lock a separate file so the lock survives replacing config.json.
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open config lock: %w", err)
	}
	for {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, unix.EINTR) {
			_ = lock.Close()
			return nil, fmt.Errorf("lock config: %w", err)
		}
	}
}

type policyConfig struct {
	document   map[string]json.RawMessage
	workspaces map[string]json.RawMessage
}

func readPolicyConfig(path string) (policyConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return policyConfig{}, fmt.Errorf("read config: %w", err)
	}
	document, err := decodeConfigObject(data)
	if err != nil {
		return policyConfig{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	workspaces, err := decodeConfigObject(document[workspacePoliciesKey])
	if err != nil {
		return policyConfig{}, fmt.Errorf("parse %s in %s: %w", workspacePoliciesKey, path, err)
	}
	return policyConfig{document: document, workspaces: workspaces}, nil
}

func decodeConfigObject(data []byte) (map[string]json.RawMessage, error) {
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

func (config policyConfig) resolvePolicy(workspace string, update WorkspacePolicy) (WorkspacePolicy, error) {
	var policy WorkspacePolicy
	if data := config.workspaces[workspace]; data != nil {
		if err := json.Unmarshal(data, &policy); err != nil {
			return WorkspacePolicy{}, fmt.Errorf("parse policy for %s: %w", workspace, err)
		}
	}
	if update.IsolationMode != "" {
		policy.IsolationMode = update.IsolationMode
	}
	if update.DeliveryMode != "" {
		policy.DeliveryMode = update.DeliveryMode
	}
	return policy.normalized()
}

func (policy WorkspacePolicy) normalized() (WorkspacePolicy, error) {
	isolationMode, err := workflow.NormalizeIsolationMode(policy.IsolationMode)
	if err != nil {
		return WorkspacePolicy{}, err
	}
	deliveryMode, err := workflow.NormalizeDeliveryMode(policy.DeliveryMode)
	if err != nil {
		return WorkspacePolicy{}, err
	}
	return WorkspacePolicy{IsolationMode: isolationMode, DeliveryMode: deliveryMode}, nil
}

func (config policyConfig) writePolicy(path, workspace string, policy WorkspacePolicy) error {
	fields, err := decodeConfigObject(config.workspaces[workspace])
	if err != nil {
		return err
	}
	fields["isolationMode"], _ = json.Marshal(policy.IsolationMode)
	fields["deliveryMode"], _ = json.Marshal(policy.DeliveryMode)
	config.workspaces[workspace], err = json.Marshal(fields)
	if err != nil {
		return err
	}
	config.document[workspacePoliciesKey], err = json.Marshal(config.workspaces)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(config.document, "", "  ")
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "config-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config file: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}
