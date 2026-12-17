package cli

import (
	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao/internal/standards"
)

func newStandardsCmd(app *App) *cobra.Command {
	var opts standards.Options
	parent := &cobra.Command{Use: "standards", Short: "Quantitative engineering standards"}
	check := &cobra.Command{Use: "check", Short: "Check tracked files against budgets and frozen baselines", Args: cobra.NoArgs,
		Long: `Check tracked files against .jtao/standards.json. Example configuration:
{
  "rules": {
    "directoryEntries": {"budget": 8},
    "fileLines": {"budget": 400, "exempt": {"gen/api.go": "generated"}},
    "duplicateLines": {"budget": 0},
    "reverseDependencies": {"budget": 0}
  },
  "layers": ["cmd", "internal", "pkg"]
}
Optional rules.fileNaming counts one violation per mismatched source filename.
Set {"style":"auto","budget":0} to infer the most frequent style across the
repository. Ties prefer camelCase, then kebab-case, then PascalCase. Any of
these styles can also be specified directly. Omit the rule to disable it.
Layers are repository-relative prefixes from high to low. Imports from a later
layer to an earlier one violate the rule. Exemptions use exact repository paths.
Without baselines, check reports STOCK. Freeze records per-rule, per-path
counts in baselines. Repeat freeze to lower limits after improvements.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := standards.Check(cmd.Context(), app.Workspace, opts)
			if r.Status != "" {
				if printErr := app.printResult(cmd, r, r.Text); printErr != nil {
					return printErr
				}
			}
			return err
		}}
	f := check.Flags()
	f.StringVar(&opts.Config, "config", "", "Configuration file relative to workspace")
	f.BoolVar(&opts.Freeze, "freeze", false, "Record stock or shrink existing baselines")
	f.BoolVar(&opts.Strict, "strict", false, "Enforce budgets even before first freeze")
	f.BoolVar(&opts.Changed, "changed", false, "Report staged and unstaged changes against HEAD")
	check.MarkFlagsMutuallyExclusive("changed", "freeze")
	parent.AddCommand(check)
	return parent
}
