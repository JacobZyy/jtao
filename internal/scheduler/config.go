package scheduler

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/JacobZyy/jtao/internal/configfile"
	"github.com/JacobZyy/jtao/internal/workflow"
)

const workspacePoliciesKey = "workspacePolicies"

// ExecutionConfig defines optional defaults for runner subprocesses.
type ExecutionConfig = configfile.ExecutionConfig

// ExecutionConfigUpdate replaces only the fields provided by the caller.
type ExecutionConfigUpdate struct {
	NodeMaxOldSpaceMB      *int               `json:"nodeMaxOldSpaceMB,omitempty"`
	ChildEnv               *map[string]string `json:"childEnv,omitempty"`
	CodexDisableMcpServers *[]string          `json:"codexDisableMcpServers,omitempty"`
}

// LoadExecutionConfig reads runner defaults from the shared config file.
func LoadExecutionConfig() (ExecutionConfig, error) {
	return configfile.LoadExecutionConfig()
}

// SaveExecutionConfig replaces the configured execution defaults.
func SaveExecutionConfig(cfg ExecutionConfig) (ExecutionConfig, error) {
	return UpdateExecutionConfig(ExecutionConfigUpdate{
		NodeMaxOldSpaceMB:      &cfg.NodeMaxOldSpaceMB,
		ChildEnv:               &cfg.ChildEnv,
		CodexDisableMcpServers: &cfg.CodexDisableMcpServers,
	})
}

// UpdateExecutionConfig validates and atomically saves selected execution settings.
func UpdateExecutionConfig(update ExecutionConfigUpdate) (ExecutionConfig, error) {
	path, err := configfile.ResolvePath()
	if err != nil {
		return ExecutionConfig{}, err
	}
	lock, err := configfile.Lock(path)
	if err != nil {
		return ExecutionConfig{}, err
	}
	defer lock.Close()

	document, err := configfile.Read(path)
	if err != nil {
		return ExecutionConfig{}, err
	}
	section, err := configfile.MergeFields(document[configfile.ExecutionKey], update)
	if err != nil {
		return ExecutionConfig{}, fmt.Errorf("update execution in %s: %w", path, err)
	}
	cfg, err := configfile.DecodeExecutionConfig(section)
	if err != nil {
		return ExecutionConfig{}, fmt.Errorf("update execution in %s: %w", path, err)
	}
	document[configfile.ExecutionKey] = section
	if err := configfile.WriteAtomic(path, document); err != nil {
		return ExecutionConfig{}, err
	}
	return cfg, nil
}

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
	lock, err := configfile.Lock(path)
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

type policyConfig struct {
	document   map[string]json.RawMessage
	workspaces map[string]json.RawMessage
}

func readPolicyConfig(path string) (policyConfig, error) {
	document, err := configfile.Read(path)
	if err != nil {
		return policyConfig{}, err
	}
	workspaces, err := configfile.DecodeObject(document[workspacePoliciesKey])
	if err != nil {
		return policyConfig{}, fmt.Errorf("parse %s in %s: %w", workspacePoliciesKey, path, err)
	}
	return policyConfig{document: document, workspaces: workspaces}, nil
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
	fields, err := configfile.DecodeObject(config.workspaces[workspace])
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
	return configfile.WriteAtomic(path, config.document)
}
