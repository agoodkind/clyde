// Command clyde owns Clyde-specific commands for transcript search, export,
// daemon, MITM, logs, and MCP.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"goodkind.io/clyde/internal/cli"
	cliRoot "goodkind.io/clyde/internal/cli/root"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/logpolicy"
	_ "goodkind.io/clyde/internal/providers/antigravity/mitmcontrib"
	_ "goodkind.io/clyde/internal/providers/claude/mitmcontrib"
	_ "goodkind.io/clyde/internal/providers/codex/mitmcontrib"
	_ "goodkind.io/clyde/internal/providers/conductor/mitmcontrib"
	_ "goodkind.io/clyde/internal/providers/cursor/mitmcontrib"
	"goodkind.io/clyde/internal/response"
	"goodkind.io/clyde/internal/slogger"
	"goodkind.io/gklog/correlation"
	"goodkind.io/gklog/version"
)

func main() {
	slog.Debug("cli.main.entry", "concern", "cmd.dispatch", "component", "cli")
	if os.Getenv("CLYDE_SELF_RELOAD_PROBE") == "1" && len(os.Args) == 2 &&
		os.Args[1] == "__clyde_self_reload_probe__" {
		_, _ = fmt.Fprintln(os.Stdout, "clyde-self-reload-probe:ok")
		os.Exit(0)
	}

	os.Exit(run())
}

func run() int {
	rootCtx := correlation.WithContext(context.Background(), correlation.New(""))
	f := cli.NewSystemFactory(cli.BuildInfo{
		Version: version.Version,
		Commit:  version.Commit,
		Date:    version.BuildTime,
	})
	root := newRoot(f)
	root.SetContext(rootCtx)
	root.SetArgs(os.Args[1:])
	command, _, findErr := root.Find(os.Args[1:])
	if findErr == nil && command.CommandPath() == "clyde daemon hard-reset" {
		// Reset validates preserved configuration before opening stores or log
		// sinks, so a configured path collision cannot overwrite protected data.
		return executeRoot(rootCtx, root, f)
	}

	cfg, err := config.LoadGlobalOrDefault()
	if err != nil {
		_ = response.WriteResult(rootCtx, os.Stderr, "config load failed: "+err.Error()+"\n")
		return 1
	}

	setupPolicy, err := logpolicy.ResolveSloggerSetup(*cfg, detectSlogRole(os.Args[1:]))
	if err != nil {
		_ = response.WriteResult(rootCtx, os.Stderr, "logging policy failed: "+err.Error()+"\n")
		return 1
	}

	closer, err := slogger.SetupWithPolicy(setupPolicy)
	if err != nil {
		_ = response.WriteResult(rootCtx, os.Stderr, "slogger setup failed: "+err.Error()+"\n")
		return 1
	}

	defer func() { _ = closer.Close() }()

	slog.Info("cli.main.start", "concern", "cmd.dispatch", "component", "cli")

	return executeRoot(rootCtx, root, f)
}

func executeRoot(rootCtx context.Context, root *cobra.Command, f *cli.Factory) int {
	if err := root.Execute(); err != nil {
		_ = response.WriteResult(rootCtx, f.IOStreams.Err, "Error: "+err.Error()+"\n")
		return 1
	}

	return 0
}

func newRoot(f *cli.Factory) *cobra.Command {
	return cliRoot.New(f)
}

func detectSlogRole(args []string) slogger.ProcessRole {
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			continue
		}

		if arg == "daemon" {
			return slogger.ProcessRoleDaemon
		}

		return slogger.ProcessRoleCLI
	}

	return slogger.ProcessRoleCLI
}
