package cli

import (
	"runtime/debug"

	"github.com/spf13/cobra"
)

// Commit is set by the Makefile via -ldflags -X.
var Commit = "unknown"

type versionInfo struct {
	Commit   string `json:"commit"`
	Modified *bool  `json:"modified,omitempty"`
}

func readBuildSettings() []debug.BuildSetting {
	if info, ok := debug.ReadBuildInfo(); ok {
		return info.Settings
	}
	return nil
}

func buildVersion(commit string, settings []debug.BuildSetting) versionInfo {
	if commit != "" && commit != "unknown" {
		return versionInfo{Commit: commit}
	}
	v := versionInfo{Commit: "unknown"}
	for _, setting := range settings {
		switch setting.Key {
		case "vcs.revision":
			if setting.Value != "" {
				v.Commit = setting.Value
			}
		case "vcs.modified":
			modified := setting.Value == "true"
			v.Modified = &modified
		}
	}
	return v
}

func newVersionCmd(app *App, version versionInfo) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the Git commit used to build jtao",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return app.printResult(cmd, version, func() string { return version.Commit })
		},
	}
}
