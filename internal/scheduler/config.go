package scheduler

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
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
	publish       bool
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

// WorkspaceSettings contains local overrides only. Project templates are resolved
// separately so saving defaults never promotes a repository command to local.
type WorkspaceSettings struct {
	WorkspacePolicy
	FinishActions       []FinishActionConfig `json:"finishActions"`
	CompletionChecklist []string             `json:"completionChecklist"`
}

type FinishActionConfig struct {
	ID             string `json:"id"`
	Label          string `json:"label,omitempty"`
	Kind           string `json:"kind"`
	TargetID       string `json:"targetId,omitempty"`
	Primary        bool   `json:"primary,omitempty"`
	Provider       string `json:"provider,omitempty"`
	PromptTemplate string `json:"promptTemplate,omitempty"`
	Command        string `json:"command,omitempty"`
	PreviewCommand string `json:"previewCommand,omitempty"`
}

func (settings WorkspaceSettings) ValidateFinishActions() error {
	seen := map[string]bool{}
	primaryCount := 0
	for _, a := range settings.FinishActions {
		if a.Primary {
			primaryCount++
		}
		id := strings.TrimSpace(a.ID)
		if id == "" || seen[id] {
			return fmt.Errorf("invalid or duplicate finish action ID %q", id)
		}
		seen[id] = true
		switch a.Kind {
		case "git_push", "deploy_target", "command", "prune_worktrees", "agent_handoff", "open_pr":
		default:
			return fmt.Errorf("unknown finish action kind %q", a.Kind)
		}
	}
	if len(settings.FinishActions) > 0 && primaryCount != 1 {
		return fmt.Errorf("finish actions require exactly one primary action")
	}
	return nil
}

func ReadWorkspaceSettings(root string) (WorkspaceSettings, error) {
	workspace, path, err := workspacePolicyLocation(root)
	if err != nil {
		return WorkspaceSettings{}, err
	}
	cfg, err := readPolicyConfig(path)
	if err != nil {
		return WorkspaceSettings{}, err
	}
	settings := WorkspaceSettings{FinishActions: []FinishActionConfig{}, CompletionChecklist: []string{}}
	if data := cfg.workspaces[workspace]; data != nil {
		if err = json.Unmarshal(data, &settings); err != nil {
			return WorkspaceSettings{}, err
		}
	}
	settings.WorkspacePolicy, err = settings.WorkspacePolicy.normalized()
	return settings, err
}

// WriteWorkspacePolicy updates the nonempty modes and returns the effective policy.
func WriteWorkspacePolicy(workspaceRoot string, update WorkspacePolicy) (WorkspacePolicy, error) {
	return WriteWorkspaceSettings(workspaceRoot, WorkspaceSettings{WorkspacePolicy: update})
}

func WriteWorkspaceSettings(workspaceRoot string, update WorkspaceSettings) (WorkspacePolicy, error) {
	if update.IsolationMode == "" && update.DeliveryMode == "" && update.FinishActions == nil && update.CompletionChecklist == nil {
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
	policy, err := config.resolvePolicy(workspace, update.WorkspacePolicy)
	if err != nil {
		return WorkspacePolicy{}, err
	}
	if err := config.writePolicy(path, workspace, policy, update); err != nil {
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

func (config policyConfig) writePolicy(path, workspace string, policy WorkspacePolicy, update WorkspaceSettings) error {
	fields, err := configfile.DecodeObject(config.workspaces[workspace])
	if err != nil {
		return err
	}
	if update.FinishActions != nil {
		if err := update.ValidateFinishActions(); err != nil {
			return err
		}
		fields["finishActions"], _ = json.Marshal(update.FinishActions)
	}
	if update.CompletionChecklist != nil {
		fields["completionChecklist"], _ = json.Marshal(update.CompletionChecklist)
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

// ReadFinishActions resolves complete definitions by ID. Never merge individual
// fields across the trust boundary, even when a local override is incomplete.
func ReadFinishActions(root string) ([]FinishAction, error) {
	workspace, path, err := workspacePolicyLocation(root)
	if err != nil {
		return nil, err
	}
	project, err := configfile.Read(filepath.Join(workspace, ".jtao", "project.json"))
	if err != nil {
		return nil, err
	}
	cfg, err := readPolicyConfig(path)
	if err != nil {
		return nil, err
	}
	local, err := configfile.DecodeObject(cfg.workspaces[workspace])
	if err != nil {
		return nil, err
	}
	var actions []FinishAction
	index := map[string]int{}
	for i, raw := range []json.RawMessage{project["finishActions"], local["finishActions"]} {
		if raw == nil {
			continue
		}
		var defs []FinishActionConfig
		if err := json.Unmarshal(raw, &defs); err != nil {
			return nil, fmt.Errorf("finishActions: %w", err)
		}
		// An explicit workspace primary takes precedence over the project's primary,
		// including when the two actions have different IDs.
		if i == 1 && slices.ContainsFunc(defs, func(d FinishActionConfig) bool { return d.Primary }) {
			for j := range actions {
				actions[j].Primary = false
			}
		}
		seen := map[string]bool{}
		for _, d := range defs {
			id := strings.TrimSpace(d.ID)
			if id == "" || seen[id] {
				return nil, fmt.Errorf("invalid or duplicate finish action ID %q", id)
			}
			seen[id] = true
			a := FinishAction{ID: id, Label: d.Label, Kind: d.Kind, Primary: d.Primary, Provider: d.Provider, PromptTemplate: d.PromptTemplate}
			if a.Label == "" {
				a.Label = id
			}
			switch a.Kind {
			case "agent_handoff", "open_pr":
			// Interpreted by the client only.
			case "git_push", "prune_worktrees":
				a.LocalExecutable = true
			case "deploy_target":
				a.TargetID = strings.TrimSpace(d.TargetID)
				a.LocalExecutable = a.TargetID != ""
			case "command":
				if i == 1 && strings.TrimSpace(d.Command) != "" {
					a.command = d.Command
					if strings.TrimSpace(d.PreviewCommand) != "" {
						a.previewCommand = d.PreviewCommand
						a.HasPreview = true
					}
					a.LocalExecutable = true
				}
			}
			if j, ok := index[id]; ok {
				actions[j] = a
			} else {
				index[id] = len(actions)
				actions = append(actions, a)
			}
		}
	}
	return actions, nil
}
