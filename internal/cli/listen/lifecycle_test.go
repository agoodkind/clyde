package listen_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/cli/root"
	"goodkind.io/clyde/internal/config"
)

func TestParallelListenersKeepOnlyRequestedDatabase(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	t.Setenv("XDG_STATE_HOME", temp)
	t.Setenv("XDG_CONFIG_HOME", temp)

	proxy, proxyDB, stopProxy := startListener(t, "mitm", "--keep")
	adapter, adapterDB, stopAdapter := startListener(t, "adapter")
	if proxy == adapter || proxyDB == adapterDB {
		t.Fatalf("shared address or database: %s %s, %s %s", proxy, proxyDB, adapter, adapterDB)
	}

	stopAdapter()
	if _, err := os.Stat(filepath.Dir(adapterDB)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private adapter directory after exit: %v", err)
	}

	stopProxy()
	if info, err := os.Stat(proxyDB); err != nil || info.Size() == 0 {
		t.Fatalf("expected a saved proxy database at %s: %v", proxyDB, err)
	}
}

func startListener(t *testing.T, args ...string) (string, string, func()) {
	t.Helper()
	factory := cli.NewSystemFactory(cli.BuildInfo{})
	factory.Config = func() (*config.Config, error) {
		cfg := config.NewConfigWithDefaults()
		cfg.Adapter.ClientIdentity = config.AdapterClientIdentity{
			SystemPromptPrefix:      "test",
			StainlessPackageVersion: "test",
			StainlessRuntime:        "go",
			StainlessRuntimeVersion: "test",
			CCVersion:               "test",
			CCEntrypoint:            "test",
		}

		return cfg, nil
	}
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = reader.Close() })
	factory.IOStreams.Out = writer
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	cmd := root.New(factory)
	cmd.SetArgs(append([]string{"listen"}, args...))
	done := make(chan error, 1)
	go func() {
		err := cmd.ExecuteContext(ctx)
		_ = writer.CloseWithError(err)
		done <- err
	}()

	lines := bufio.NewScanner(reader)
	read := func(prefix string) string {
		t.Helper()
		if !lines.Scan() || !strings.HasPrefix(lines.Text(), prefix) {
			t.Fatalf("expected %q, got %q: %v", prefix, lines.Text(), lines.Err())
		}

		return strings.TrimPrefix(lines.Text(), prefix)
	}
	address := read("Listening on http://")
	database := read("Database: ")
	if _, err := os.Stat(database); err != nil {
		t.Fatal(err)
	}

	return address, database, func() {
		t.Helper()
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
