// Package root builds the top-level Clyde Cobra command tree.
package root

import (
	"github.com/spf13/cobra"

	"goodkind.io/clyde/internal/cli"
	cliAuth "goodkind.io/clyde/internal/cli/auth"
	"goodkind.io/clyde/internal/cli/daemon"
	cliHooks "goodkind.io/clyde/internal/cli/hooks"
	"goodkind.io/clyde/internal/cli/listen"
	cliMITM "goodkind.io/clyde/internal/cli/mitm"
	"goodkind.io/clyde/internal/cli/output"
	cliStatus "goodkind.io/clyde/internal/cli/status"
	"goodkind.io/clyde/internal/clispec"
	"goodkind.io/gklog/version"
)

// New builds the root clyde Cobra command with all registered subcommands.
//
// Global flags, help rendering, generated conversation commands, and
// handwritten operational commands are attached before returning.
//
// Results:
//   - command: configured root Cobra command ready for execution.
func New(factory *cli.Factory) *cobra.Command {
	conversationProviders := clispec.ConversationProviderList()
	rootCmd := &cobra.Command{
		Use:   "clyde",
		Short: "Search, inspect, and export " + conversationProviders + " transcripts",
		Long: "Clyde reads raw " + conversationProviders +
			" conversation artifacts and exposes them through terminal commands " +
			"and an MCP server, alongside the background daemon, the MITM " +
			"capture proxy, log inspection, and transcript export.",
		Example: cli.ConversationBrowseCommand() +
			" --limit 20\nclyde conversation export zed:1a2b3c",
		Version: version.Version,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	rootCmd.CompletionOptions.DisableDefaultCmd = true
	rootCmd.SilenceErrors = true
	rootCmd.SetIn(factory.IOStreams.In)
	rootCmd.SetOut(factory.IOStreams.Out)
	rootCmd.SetErr(factory.IOStreams.Err)

	cli.RegisterGlobalFlags(rootCmd)
	output.PersistentFlag(rootCmd)

	reg := clispec.NewConversationRegistry()

	for _, cmd := range []clispec.HandwrittenCommand{
		{Build: cliAuth.NewCmd, Parent: nil},
		{Build: daemon.NewCmd, Parent: nil},
		{Build: daemon.NewConversationIndexCmd, Parent: clispec.ConversationGroup()},
		{Build: cliHooks.NewCmd, Parent: nil},
		{Build: listen.NewCmd, Parent: nil},
		{Build: cliMITM.NewCmd, Parent: nil},
		{Build: cliStatus.NewCmd, Parent: nil},
	} {
		reg.AddHandwritten(cmd)
	}

	for _, command := range clispec.RenderCobra(reg, factory) {
		rootCmd.AddCommand(command)
	}

	cli.InstallHelpRendering(rootCmd)

	return rootCmd
}
