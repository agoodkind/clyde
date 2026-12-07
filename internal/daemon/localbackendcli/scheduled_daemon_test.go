package localbackendcli_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/daemon"
	"goodkind.io/clyde/internal/daemon/localtest"
	"goodkind.io/clyde/internal/sandbox"
)

const scheduledLocalProofConfig = `[conversation.semantic]
backend = "local"
collection_id = "clyde-sandbox"
local_root = %q
ingestion_enabled = true
search_enabled = true

[adapter]
enabled = false

[mitm]
enabled_default = false
`

// startScheduledLocalProofDaemon runs real refresh and ingestion passes on
// request. The sandbox roots remain available for a later subprocess restart.
func startScheduledLocalProofDaemon(
	t *testing.T,
	binaryPath string,
	home string,
	localRoot string,
) (*localProofDaemon, func()) {
	t.Helper()
	roots := newLocalProofRoots(t)
	environment := localProofSandboxEnvironment(t, home, roots)
	restore := useProofProviderEnvironment(t, environment)
	t.Cleanup(restore)
	configPath := filepath.Join(roots.Config, "clyde", "config.toml")
	writeLocalProofFile(t, configPath, fmt.Sprintf(scheduledLocalProofConfig, localRoot))

	refresh := make(chan daemon.ConversationPassRequest)
	ingest := make(chan daemon.ConversationPassRequest)
	scheduled := daemon.WithConversationPassRequests(
		t.Context(),
		refresh,
		func(backend config.ConversationSemanticBackend) <-chan daemon.ConversationPassRequest {
			if backend == config.ConversationSemanticBackendLocal {
				return ingest
			}

			return nil
		},
	)
	ctx, cancel := context.WithCancel(scheduled)
	stderr := &localProofBuffer{}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	done := make(chan error, 1)
	go func() { done <- daemon.RunContext(ctx, log) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("stop scheduled sandbox: %v\n%s", err, stderr.String())
			}
		case <-time.After(sandboxStopTimeout):
			t.Errorf("scheduled sandbox did not stop\n%s", stderr.String())
		}

		restore()
	})
	t.Cleanup(stop)

	fixture := &localProofDaemon{
		binaryPath:  binaryPath,
		roots:       roots,
		environment: environment,
		stderr:      stderr,
		stop:        stop,
	}
	fixture.waitForControl(t)

	return fixture, func() {
		localtest.RunConversationPass(t, refresh)
		localtest.RunConversationPass(t, ingest)
	}
}

func newLocalProofRoots(t *testing.T) sandbox.Roots {
	t.Helper()
	roots, err := sandbox.NewRoots()
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	t.Cleanup(func() {
		if err := os.RemoveAll(roots.Base); err != nil {
			t.Errorf("remove sandbox: %v", err)
		}
	})

	return roots
}

func localProofSandboxEnvironment(t *testing.T, home string, roots sandbox.Roots) []string {
	t.Helper()
	environment := localProofProviderEnvironment(t, home)

	for _, variable := range sandbox.Env(roots) {
		environment = append(environment, variable.Name+"="+variable.Value)
	}

	return environmentWith(environment...)
}

// seedLocalProofRawCache prepares the raw conversation index before a daemon
// starts. Each daemon still runs semantic ingestion on its own state directory.
func seedLocalProofRawCache(t *testing.T, home string, roots sandbox.Roots) string {
	t.Helper()
	restore := useProofProviderEnvironment(t, localProofSandboxEnvironment(t, home, roots))
	defer restore()
	if err := daemon.RunInitialConversationIndex(t.Context(), io.Discard, nil); err != nil {
		t.Fatalf("seed raw conversation cache: %v", err)
	}

	path, err := filepath.Rel(roots.Cache, conversation.CachePath())
	if err != nil {
		t.Fatalf("locate raw conversation cache: %v", err)
	}

	return path
}
