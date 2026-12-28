// Package command runs Clyde's Cobra commands in the test process.
package command

import (
	"bytes"
	"context"
	"strings"

	"github.com/spf13/cobra"
	"goodkind.io/clyde/internal/cli"
	daemoncli "goodkind.io/clyde/internal/cli/daemon"
	"goodkind.io/clyde/internal/cli/output"
	"goodkind.io/clyde/internal/cli/status"
	"goodkind.io/clyde/internal/clispec"
)

// Run executes one Cobra command and returns its combined output and error.
//
// Pass the arguments in the order Clyde receives them on the command line.
//
// Read conversation search help with:
//
//	output, err := Run(ctx, "conversation", "search", "--help")
//	if err != nil {
//		return err
//	}
//	fmt.Println(string(output))
func Run(ctx context.Context, args ...string) ([]byte, error) {
	var outputBuffer bytes.Buffer
	var buildInfo cli.BuildInfo
	factory := cli.NewSystemFactory(buildInfo)
	factory.IOStreams = &cli.IOStreams{
		In:  strings.NewReader(""),
		Out: &outputBuffer,
		Err: &outputBuffer,
	}
	root := &cobra.Command{Use: "clyde", SilenceUsage: true, SilenceErrors: true}
	root.SetIn(factory.IOStreams.In)
	root.SetOut(factory.IOStreams.Out)
	root.SetErr(factory.IOStreams.Err)
	cli.RegisterGlobalFlags(root)
	output.PersistentFlag(root)
	registry := clispec.NewConversationRegistry()
	registry.AddHandwritten(clispec.HandwrittenCommand{
		Build:  daemoncli.NewConversationIndexCmd,
		Parent: clispec.ConversationGroup(),
	})
	registry.AddHandwritten(clispec.HandwrittenCommand{
		Build:  status.NewCmd,
		Parent: nil,
	})
	root.AddCommand(clispec.RenderCobra(registry, factory)...)
	cli.InstallHelpRendering(root)
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)

	return outputBuffer.Bytes(), err
}
