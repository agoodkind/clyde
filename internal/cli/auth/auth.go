// Package auth exposes Clyde's provider authentication CLI commands.
package auth

import (
	"github.com/spf13/cobra"

	"goodkind.io/clyde/internal/cli"
)

// NewCmd builds the top-level auth command group.
//
// Subcommands manage Clyde-owned OAuth tokens under Clyde's state directory
// without modifying provider-owned credential stores.
//
// Results:
//   - command: Cobra command tree rooted at "auth".
func NewCmd(factory *cli.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Manage Clyde-owned provider authentication tokens",
		Long: "Manage Clyde-owned provider authentication tokens stored under " +
			"Clyde's state directory without modifying provider-owned " +
			"credential files or Keychain entries.",
		Example: "clyde auth antigravity login\n" +
			"clyde auth anthropic status\n" +
			"clyde auth codex status",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(
		newAntigravityCmd(factory, defaultAntigravityDeps()),
		newAnthropicCmd(factory, defaultAnthropicDeps()),
		newCodexCmd(factory, defaultCodexDeps()),
	)

	return cmd
}
