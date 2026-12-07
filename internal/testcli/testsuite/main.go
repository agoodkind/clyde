// Command testsuite builds the Clyde subprocess fixtures before running tests.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"goodkind.io/clyde/internal/testcli"
)

var errSuiteArguments = errors.New("expected no arguments or --make")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		slog.ErrorContext(ctx, "testsuite.failed", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	directory, err := os.MkdirTemp("", "clyde-test-suite-")
	if err != nil {
		slog.ErrorContext(ctx, "testsuite.fixture_directory.failed", "err", err)

		return fmt.Errorf("create fixture directory: %w", err)
	}

	runErr := runTests(ctx, directory, args)
	if err := os.RemoveAll(directory); err != nil {
		slog.ErrorContext(ctx, "testsuite.fixture_cleanup.failed", "path", directory, "err", err)

		return errors.Join(runErr, fmt.Errorf("remove fixture directory: %w", err))
	}

	return runErr
}

func runTests(ctx context.Context, directory string, args []string) error {
	environment, err := testcli.PrepareSuite(ctx, directory, os.Stderr)
	if err != nil {
		slog.ErrorContext(ctx, "testsuite.prepare.failed", "err", err)

		return fmt.Errorf("prepare Clyde test fixtures: %w", err)
	}

	var command *exec.Cmd
	switch {
	case len(args) == 0:
		command = exec.CommandContext(
			ctx,
			"go",
			"test",
			"-race",
			"-shuffle=on",
			"-count=1",
			"-timeout=8m",
			"./...",
		)
	case len(args) == 1 && args[0] == "--make":
		command = exec.CommandContext(ctx, "make", "test", "GO_TEST_TARGETS=-count=1 -json ./...")
	default:
		return errSuiteArguments
	}

	command.Env = append(os.Environ(), environment...)
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		slog.ErrorContext(ctx, "testsuite.run.failed", "err", err)

		return fmt.Errorf("run Clyde tests: %w", err)
	}

	return nil
}
