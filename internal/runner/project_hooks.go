package runner

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// ProjectHookSummary describes the command hooks configured for a project's Stop event.
type ProjectHookSummary struct {
	HasStopHook bool
	SourcePath  string   // First file with a Stop command, with Claude local settings checked first.
	Entries     []string // One summary per command from the matching project files.
}

// DetectProjectStopHooks reads the provider's project JSON files without running their commands.
func DetectProjectStopHooks(workspaceRoot, provider string) ProjectHookSummary {
	if strings.TrimSpace(workspaceRoot) == "" {
		return ProjectHookSummary{}
	}

	var paths []string
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex":
		paths = []string{".codex/hooks.json"}
	case "claude":
		paths = []string{".claude/settings.local.json", ".claude/settings.json"}
	default:
		return ProjectHookSummary{}
	}

	var summary ProjectHookSummary
	for _, path := range paths {
		source := filepath.Join(workspaceRoot, path)
		entries := readProjectStopHookEntries(source)
		if len(entries) == 0 {
			continue
		}
		if !summary.HasStopHook {
			summary.HasStopHook = true
			summary.SourcePath = source
		}
		summary.Entries = append(summary.Entries, entries...)
	}
	return summary
}

func readProjectStopHookEntries(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var config struct {
		Hooks map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return nil
	}
	var groups []struct {
		Hooks []struct {
			Type          string `json:"type"`
			Command       string `json:"command"`
			StatusMessage string `json:"statusMessage"`
			Description   string `json:"description"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(config.Hooks["Stop"], &groups); err != nil {
		return nil
	}

	var entries []string
	for _, group := range groups {
		for _, hook := range group.Hooks {
			command := strings.TrimSpace(hook.Command)
			if hook.Type != "command" || command == "" {
				continue
			}
			entries = append(entries, cmp.Or(strings.TrimSpace(hook.StatusMessage), strings.TrimSpace(hook.Description), command))
		}
	}
	return entries
}
