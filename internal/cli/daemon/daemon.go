package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"goodkind.io/clyde/internal/cli"
)

// ReloadCommandTimeout is the shared timeout for daemon reload command paths.
const ReloadCommandTimeout = 75 * time.Second

// NewCmd is part of Clyde's typed adapter surface.
func NewCmd(f *cli.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "daemon",
		Short:   "Manage the background daemon",
		Long:    "Manage the background daemon process and its control-plane commands.",
		Example: "clyde daemon run",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newSandboxCmd(f))

	return cmd
}

// NewConversationIndexCmd returns the `index` command group of the search index
// check and backfills.
func NewConversationIndexCmd(f *cli.Factory) *cobra.Command {
	index := &cobra.Command{
		Use:     "index",
		Short:   "Check and repair the conversation search index",
		Long:    "Check the conversation search index and write missing labels or documents into it.",
		Example: "clyde conversation index verify\nclyde conversation index backfill-scalars",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	index.AddCommand(newVerifySearchIndexCmd(f))
	index.AddCommand(newBackfillConversationScalarsCmd(f))
	index.AddCommand(newBackfillConversationDocumentsCmd(f))
	index.AddCommand(newCopySharedIndexCmd(f))
	index.AddCommand(newRepairConversationTimestampsCmd(f))

	return index
}

// ReloadCommandError normalizes reload command errors into user-facing wording.
func ReloadCommandError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf(
			"the daemon did not confirm the reload within %s. "+
				"Check `clyde status --once` and the daemon log, then rerun `clyde daemon reload`. %w",
			ReloadCommandTimeout,
			err,
		)
	}

	return err
}
