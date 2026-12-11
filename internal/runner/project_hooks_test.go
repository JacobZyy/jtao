package runner

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDetectProjectStopHooks(t *testing.T) {
	const (
		codexHooks     = ".codex/hooks.json"
		claudeSettings = ".claude/settings.json"
		claudeLocal    = ".claude/settings.local.json"
		codexStop      = `{
			"hooks": {
				"PostToolUse": [{"hooks": [{"type": "command", "command": "format-file"}]}],
				"Stop": [
					{"hooks": [
						{"type": "command", "command": "lint-changes", "statusMessage": " Linting changes ", "description": "Check style"},
						{"type": "prompt", "prompt": "Review the work"},
						{"type": "command", "command": "test-changes", "statusMessage": " ", "description": "Test changed modules"}
					]},
					{"hooks": [{"type": "command", "command": "check-diff"}]}
				]
			}
		}`
		claudeSharedStop = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"check-project"}]}]}}`
		claudeLocalStop  = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"check-local"}]}]}}`
	)

	for _, tt := range []struct {
		name     string
		provider string
		files    map[string]string
		source   string
		entries  []string
	}{
		{
			name: "Codex Stop groups and summary priorities", provider: "codex",
			files:  map[string]string{codexHooks: codexStop, claudeSettings: claudeSharedStop},
			source: codexHooks, entries: []string{"Linting changes", "Test changed modules", "check-diff"},
		},
		{
			name: "Claude shared settings with invalid local settings", provider: "claude",
			files:  map[string]string{claudeSettings: claudeSharedStop, claudeLocal: `{"hooks":`},
			source: claudeSettings, entries: []string{"check-project"},
		},
		{
			name: "Claude local settings", provider: "claude",
			files:  map[string]string{claudeLocal: claudeLocalStop},
			source: claudeLocal, entries: []string{"check-local"},
		},
		{
			name: "Claude reads both project files", provider: "claude",
			files:  map[string]string{claudeSettings: claudeSharedStop, claudeLocal: claudeLocalStop},
			source: claudeLocal, entries: []string{"check-local", "check-project"},
		},
		{
			name: "Codex ignores Claude settings", provider: "codex",
			files: map[string]string{claudeSettings: claudeSharedStop, claudeLocal: claudeLocalStop},
		},
		{
			name: "Claude ignores Codex hooks", provider: "claude",
			files: map[string]string{codexHooks: codexStop},
		},
		{
			name: "Unknown provider", provider: "other",
			files: map[string]string{codexHooks: codexStop},
		},
		{name: "Missing files", provider: "codex"},
		{
			name: "Invalid JSON", provider: "codex",
			files: map[string]string{codexHooks: codexStop + "trailing text"},
		},
		{
			name: "Nonstandard Stop layout", provider: "codex",
			files: map[string]string{codexHooks: `{"hooks":{"Stop":[{"type":"command","command":"test-changes"}]}}`},
		},
		{
			name: "Event names are case sensitive", provider: "codex",
			files: map[string]string{codexHooks: `{"hooks":{"stop":[{"hooks":[{"type":"command","command":"test-changes"}]}]}}`},
		},
		{
			name: "No usable Stop commands", provider: "codex",
			files: map[string]string{codexHooks: `{
				"hooks": {"Stop": [{"hooks": [
					{"type":"prompt","command":"test-changes"},
					{"type":"command","statusMessage":"Missing command"},
					{"type":"command","command":" \t "},
					{"command":"missing-type"}
				]}]}
			}`},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for name, contents := range tt.files {
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			want := ProjectHookSummary{HasStopHook: tt.source != "", Entries: tt.entries}
			if want.HasStopHook {
				want.SourcePath = filepath.Join(root, tt.source)
			}
			got := DetectProjectStopHooks(root, tt.provider)
			if got.HasStopHook != want.HasStopHook || got.SourcePath != want.SourcePath || !slices.Equal(got.Entries, want.Entries) {
				t.Fatalf("DetectProjectStopHooks() = %+v, want %+v", got, want)
			}
		})
	}
}
