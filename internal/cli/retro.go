package cli

import (
	"github.com/JacobZyy/jtao/internal/retro"
	"github.com/spf13/cobra"
)

func newRetroCmd(app *App) *cobra.Command {
	return &cobra.Command{Use: "retro", Short: "Propose improvements from workflow and Git history (read-only)", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		report, err := retro.Analyze(cmd.Context(), app.Workspace)
		if err != nil {
			return err
		}
		return app.printResult(cmd, report, report.Text)
	}}
}
