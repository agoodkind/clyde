// Package testcli supplies the executable for tests that start a Clyde process.
package testcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"goodkind.io/clyde/internal/clock"
)

const (
	binaryEnv          = "CLYDE_TEST_BINARY"
	resetManagerEnv    = "CLYDE_TEST_RESET_SERVICE_MANAGER"
	clydeBuildTarget   = "./cmd/clyde"
	resetManagerTarget = "./internal/daemon/testdata/reset-service-manager"
)

var (
	errExecutablePathRelative = errors.New("must be an absolute executable path")
	errExecutableFileInvalid  = errors.New("is not an executable file")

	buildDirectory  string
	sharedDirectory = sync.OnceValues(makeBuildDirectory)
	sharedBinary    = sync.OnceValues(func() (string, error) {
		return findOrBuild(binaryEnv, "clyde", clydeBuildTarget)
	})
	sharedResetManager = sync.OnceValues(func() (string, error) {
		return findOrBuild(resetManagerEnv, "reset-service-manager", resetManagerTarget)
	})
)

// Binary returns the Clyde executable for a subprocess test.
//
// Set CLYDE_TEST_BINARY to an absolute executable path to share one build.
// Without that variable, Binary builds once per test package.
//
// Start a subprocess with:
//
//	exec.CommandContext(t.Context(), testcli.Binary(t), "daemon", "status")
func Binary(t *testing.T) string {
	t.Helper()

	return requireBinary(t, sharedBinary)
}

// ResetServiceManager returns the fixture executable for native reset tests.
//
// Set CLYDE_TEST_RESET_SERVICE_MANAGER to share a build across test packages.
// Without that variable, ResetServiceManager builds once per test package.
//
// Start the reset service manager fixture with:
//
//	exec.CommandContext(t.Context(), testcli.ResetServiceManager(t), "status")
func ResetServiceManager(t *testing.T) string {
	t.Helper()

	return requireBinary(t, sharedResetManager)
}

func requireBinary(t *testing.T, resolve func() (string, error)) string {
	t.Helper()
	path, err := resolve()
	if err != nil {
		t.Fatal(err)
	}

	return path
}

// Cleanup removes any executables that the test package builds.
//
// The suite launcher removes its own executables. Cleanup removes temporary
// builds from direct package runs.
//
// TestMain calls Cleanup after the tests finish:
//
//	result := m.Run()
//	if err := testcli.Cleanup(); err != nil {
//		os.Exit(1)
//	}
//	os.Exit(result)
func Cleanup() error {
	if buildDirectory == "" {
		return nil
	}

	if err := os.RemoveAll(buildDirectory); err != nil {
		slog.Error("testcli.cleanup.failed", "path", buildDirectory, "err", err)

		return fmt.Errorf("remove CLI build directory: %w", err)
	}

	return nil
}

func makeBuildDirectory() (string, error) {
	directory, err := os.MkdirTemp("", "clyde-test-cli-")
	if err != nil {
		slog.Error("testcli.build_directory.failed", "err", err)

		return "", fmt.Errorf("create CLI build directory: %w", err)
	}

	buildDirectory = directory

	return directory, nil
}

func findOrBuild(environment string, name string, target string) (string, error) {
	if path, ok := os.LookupEnv(environment); ok {
		if !filepath.IsAbs(path) {
			return "", fmt.Errorf("%s %w", environment, errExecutablePathRelative)
		}

		info, err := os.Stat(path)
		if err != nil {
			slog.Error("testcli.executable.stat_failed", "environment", environment, "err", err)

			return "", fmt.Errorf("read %s executable: %w", environment, err)
		}

		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return "", fmt.Errorf("%s %w: %s", environment, errExecutableFileInvalid, path)
		}

		return path, nil
	}

	root, err := repositoryRoot()
	if err != nil {
		return "", err
	}

	directory, err := sharedDirectory()
	if err != nil {
		return "", err
	}

	path := filepath.Join(directory, name)
	if err := buildExecutable(context.Background(), root, path, target, os.Stderr); err != nil {
		return "", err
	}

	return path, nil
}

// PrepareSuite builds the subprocess fixtures and starts Clyde once.
//
// Use a temporary directory for the executables. Setup timings go to output.
// Add the returned variables to the test command's environment.
//
//	environment, err := testcli.PrepareSuite(ctx, directory, os.Stderr)
//	if err != nil {
//		return err
//	}
//	cmd.Env = append(os.Environ(), environment...)
func PrepareSuite(ctx context.Context, directory string, output io.Writer) ([]string, error) {
	root, err := repositoryRoot()
	if err != nil {
		return nil, err
	}

	clyde := filepath.Join(directory, "clyde")
	manager := filepath.Join(directory, "reset-service-manager")
	if err := buildExecutable(ctx, root, clyde, clydeBuildTarget, output); err != nil {
		return nil, err
	}

	if err := buildExecutable(ctx, root, manager, resetManagerTarget, output); err != nil {
		return nil, err
	}

	started := clock.Now()
	probe := exec.CommandContext(ctx, clyde, "__clyde_self_reload_probe__")
	probe.Env = append(os.Environ(), "CLYDE_SELF_RELOAD_PROBE=1")
	if result, err := probe.CombinedOutput(); err != nil {
		slog.ErrorContext(ctx, "testcli.first_launch.failed", "err", err)

		return nil, fmt.Errorf("start Clyde test executable: %w\n%s", err, result)
	}

	_, _ = fmt.Fprintf(
		output,
		"Started Clyde in %s.\n",
		clock.Since(started).Round(time.Millisecond),
	)

	return []string{binaryEnv + "=" + clyde, resetManagerEnv + "=" + manager}, nil
}

func buildExecutable(
	ctx context.Context,
	root string,
	path string,
	target string,
	output io.Writer,
) error {
	name := filepath.Base(path)
	started := clock.Now()
	command := exec.CommandContext(ctx, "go", "build", "-ldflags=-w", "-o", path, target)
	command.Dir = root
	if result, err := command.CombinedOutput(); err != nil {
		slog.ErrorContext(ctx, "testcli.build.failed", "target", target, "err", err)

		return fmt.Errorf("build %s test executable: %w\n%s", name, err, result)
	}

	_, _ = fmt.Fprintf(
		output,
		"Built %s in %s.\n",
		name,
		clock.Since(started).Round(time.Millisecond),
	)

	return nil
}

func repositoryRoot() (string, error) {
	directory, err := os.Getwd()
	if err != nil {
		slog.Error("testcli.working_directory.failed", "err", err)

		return "", fmt.Errorf("locate working directory: %w", err)
	}

	for {
		_, err := os.Stat(filepath.Join(directory, "go.mod"))
		if err == nil {
			return directory, nil
		}

		if !errors.Is(err, os.ErrNotExist) {
			slog.Error("testcli.module.stat_failed", "directory", directory, "err", err)

			return "", fmt.Errorf("locate go.mod: %w", err)
		}

		parent := filepath.Dir(directory)
		if parent == directory {
			slog.Error("testcli.module.not_found", "err", os.ErrNotExist)

			return "", fmt.Errorf("find go.mod above the working directory: %w", os.ErrNotExist)
		}

		directory = parent
	}
}
