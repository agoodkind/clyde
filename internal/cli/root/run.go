package root

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/daemon"
	"goodkind.io/clyde/internal/logpolicy"
	"goodkind.io/clyde/internal/response"
	"goodkind.io/clyde/internal/slogger"
	"goodkind.io/gklog/correlation"
	"goodkind.io/gklog/version"
)

// Run executes the process arguments and returns the CLI exit code.
//
// It initializes logging after resolving the command. The sandbox and reset
// commands must select or validate their own paths before opening files.
//
// Example output from the daemon reload probe:
//
//	clyde-self-reload-probe:ok
func Run() int {
	if os.Getenv("CLYDE_SELF_RELOAD_PROBE") == "1" && len(os.Args) == 2 &&
		os.Args[1] == "__clyde_self_reload_probe__" {
		_, _ = fmt.Fprintln(os.Stdout, "clyde-self-reload-probe:ok")

		return 0
	}

	rootCtx := correlation.WithContext(context.Background(), correlation.New(""))
	factory := cli.NewSystemFactory(cli.BuildInfo{
		Version: version.Version,
		Commit:  version.Commit,
		Date:    version.BuildTime,
	})
	root := New(factory)
	root.SetContext(rootCtx)
	root.SetArgs(os.Args[1:])
	command, _, findErr := root.Find(os.Args[1:])
	if findErr == nil && command.CommandPath() == "clyde daemon sandbox" {
		// The sandbox must select its private state directory before opening logs.
		return executeRoot(rootCtx, root, factory)
	}

	if findErr == nil && command.CommandPath() == "clyde daemon hard-reset" {
		// Reset validates preserved configuration before opening stores or log
		// sinks, so a configured path collision cannot overwrite protected data.
		return executeRoot(rootCtx, root, factory)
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

	if findErr == nil && command.CommandPath() == "clyde daemon worker" {
		daemon.ConfigureWorkerLogs(&setupPolicy)
	}

	closer, err := slogger.SetupWithPolicyContext(rootCtx, setupPolicy)
	if err != nil {
		_ = response.WriteResult(rootCtx, os.Stderr, "slogger setup failed: "+err.Error()+"\n")

		return 1
	}

	defer func() { _ = closer.Close() }()

	slog.Info("cli.main.start", "concern", "cmd.dispatch", "component", "cli")

	return executeRoot(rootCtx, root, factory)
}

func executeRoot(rootCtx context.Context, root *cobra.Command, factory *cli.Factory) int {
	if err := root.Execute(); err != nil {
		_ = response.WriteResult(rootCtx, factory.IOStreams.Err, "Error: "+err.Error()+"\n")

		return 1
	}

	return 0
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
