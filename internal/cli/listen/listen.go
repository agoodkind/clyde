// Package listen records a proxy or adapter in a private database.
package listen

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"unicode"

	"github.com/spf13/cobra"

	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/daemon"
	"goodkind.io/clyde/internal/mitm/capture"
)

const maxPort = 65535

var (
	errInvalidPort = errors.New("--port must be between 1 and 65535")
	errEmptyName   = errors.New("specify a nonempty listener name or omit it")
	errNamedCursor = errors.New("use --cursor without a listener name")
)

// NewCmd builds the commands for recording one listener at a time.
//
// Each command starts a foreground listener with a private capture directory.
//
//	clyde listen mitm cli.codex
//	clyde listen adapter --keep
func NewCmd(factory *cli.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "listen",
		Short: "Run a local listener with its own capture database",
		Long: "Run one listener in the foreground. Each command prints its address and SQLite path, " +
			"then one line per saved exchange. Run multiple commands in parallel for separate captures. " +
			"Press Ctrl-C to stop and delete the capture unless --keep is set.",
		Example: "clyde listen mitm\nclyde listen adapter --keep",
		Args:    cobra.NoArgs,
	}
	cmd.AddCommand(
		newListenerCmd(factory, daemon.ListenerMITM),
		newListenerCmd(factory, daemon.ListenerAdapter),
	)

	return cmd
}

func newListenerCmd(factory *cli.Factory, mode daemon.ListenerMode) *cobra.Command {
	var keep bool
	var options daemon.ListenerOptions
	options.Mode = mode
	cmd := &cobra.Command{
		Args: cobra.MaximumNArgs(1),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("port") && (options.Port < 1 || options.Port > maxPort) {
				return errInvalidPort
			}

			if len(args) == 1 {
				if strings.TrimSpace(args[0]) == "" {
					return errEmptyName
				}

				if options.Cursor {
					return errNamedCursor
				}

				options.Name = args[0]
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd.Context(), factory, options, keep)
		},
	}
	cmd.Flags().IntVar(
		&options.Port,
		"port",
		0,
		"Listen on this local port (default: choose an available port)",
	)
	cmd.Flags().BoolVar(&keep, "keep", false, "Keep the private capture directory after exit")
	switch mode {
	case daemon.ListenerMITM:
		cmd.Use = "mitm [listener]"
		cmd.Short = "Run a local MITM proxy and record its exchanges"
		cmd.Long = "Set the client's HTTPS proxy to the printed address. " +
			"Supply a configured listener ID to label its requests. " +
			"Clyde skips hooks that edit traffic unless --hooks is set. " +
			"Ctrl-C stops the proxy and deletes its private database unless --keep is set."
		cmd.Example = "clyde listen mitm\nclyde listen mitm cli.codex --hooks --keep"
		cmd.Flags().BoolVar(
			&options.Hooks,
			"hooks",
			false,
			"Run configured hooks that can change requests or responses",
		)
	case daemon.ListenerAdapter:
		cmd.Use = "adapter [listener]"
		cmd.Short = "Run a local adapter and record client and provider exchanges"
		cmd.Long = "Use the printed address as the adapter endpoint. " +
			"Supply a listener name to reuse its logins and response format. " +
			"Clyde prints each exchange after saving it to SQLite. " +
			"Ctrl-C stops the adapter and deletes its private database unless --keep is set."
		cmd.Example = "clyde listen adapter\nclyde listen adapter --cursor\nclyde listen adapter gemini --keep"
		cmd.Flags().BoolVar(
			&options.Cursor,
			"cursor",
			false,
			"Use the Cursor contract for an unnamed listener",
		)
	}

	return cmd
}

func run(
	ctx context.Context,
	factory *cli.Factory,
	options daemon.ListenerOptions,
	keep bool,
) error {
	cfg, err := factory.Config()
	if err != nil {
		slog.ErrorContext(ctx, "cli.listen.config_failed", "err", err)

		return fmt.Errorf("load listener configuration: %w", err)
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	dir, err := os.MkdirTemp("", "clyde-listen-")
	if err != nil {
		slog.ErrorContext(ctx, "cli.listen.temp_dir_failed", "err", err)

		return fmt.Errorf("create private capture directory: %w", err)
	}

	started := false
	options.Dir = dir
	options.Ready = func(address, database string) {
		started = true
		_, _ = fmt.Fprintf(
			factory.IOStreams.Out,
			"Listening on http://%s\nDatabase: %s\n",
			address,
			database,
		)
	}
	options.Committed = func(summary capture.Summary) {
		writeSummary(factory.IOStreams.Out, options.Mode, summary)
	}

	err = daemon.RunListener(ctx, cfg, options, slog.Default())
	if err != nil {
		slog.ErrorContext(ctx, "cli.listen.failed", "mode", options.Mode, "err", err)
		err = fmt.Errorf("run %s listener: %w", options.Mode, err)
	}

	if !keep || !started {
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			slog.ErrorContext(ctx, "cli.listen.cleanup_failed", "path", dir, "err", removeErr)

			return errors.Join(
				err,
				fmt.Errorf("remove private capture directory %s: %w", dir, removeErr),
			)
		}
	}

	return err
}

func writeSummary(out io.Writer, mode daemon.ListenerMode, summary capture.Summary) {
	label := "egress"
	target := summary.Host
	if index := strings.IndexAny(target, "/?#"); index >= 0 {
		target = target[:index]
	}

	target = target[strings.LastIndexByte(target, '@')+1:]
	switch {
	case mode == daemon.ListenerMITM:
		label = "mitm"
	case summary.Client == "adapter.ingress":
		label = "ingress"
		target, _, _ = strings.Cut(summary.Path, "?")
		target, _, _ = strings.Cut(target, "#")
	}

	_, _ = fmt.Fprintf(
		out,
		"%s  #%d  %s  %s  %s  %d  %d ms\n",
		summary.Timestamp.UTC().Format("15:04:05Z"),
		summary.ID,
		label,
		terminalText(summary.Method),
		terminalText(target),
		summary.Status,
		summary.Duration.Milliseconds(),
	)
}

func terminalText(value string) string {
	return strings.Map(
		func(r rune) rune {
			if !unicode.IsPrint(r) {
				return -1
			}

			return r
		},
		value,
	)
}
