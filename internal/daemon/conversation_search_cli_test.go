package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	clydev1 "goodkind.io/clyde/api/clyde/v1"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const embeddingRefusalCause = "context_length_exceeded at unix:///private/run/search.sock from lm-semantic-search using NV-EmbedCode-7b-v1 with credential sk-private"

// CheckSearchCommandEmbeddingRefusal verifies that Cobra reports a sanitized RPC error.
func CheckSearchCommandEmbeddingRefusal(t *testing.T, run cliTestRun) {
	t.Helper()
	searchIndex := &fakeSearchIndex{records: nil, matchingErr: nil}
	semantic := &fakeSemanticSearch{
		hits: nil,
		err:  status.Error(codes.InvalidArgument, embeddingRefusalCause),
	}
	startConversationTestServer(
		t,
		&controlServer{
			index: conversation.NewIndex(
				newConversationRegistry(),
				config.ConversationConfig{},
			),
			searchSource: &semanticConversationSearchSource{
				index: searchIndex,
				searchClient: func() conversationSemanticSearchClient {
					return semantic
				},
				collectionID: "conversations",
			},
		},
	)

	outputBytes, err := run(t.Context(), "conversation", "search", "--query", "alpha beta gamma")
	if err == nil {
		t.Fatalf("conversation search succeeded; output:\n%s", outputBytes)
	}

	output := string(outputBytes) + err.Error()

	for _, expected := range []string{
		string(conversationSearchSourceRefused),
		"conversation search source refused the query",
	} {
		if !strings.Contains(output, expected) {
			t.Fatalf("conversation search output missing %q:\n%s", expected, output)
		}
	}

	for _, unsafeText := range []string{
		"rpc error:",
		"code = ",
		"desc = ",
		"daemon rpc:",
		"/private/run/search.sock",
		"lm-semantic-search",
		"NV-EmbedCode-7b-v1",
		"sk-private",
	} {
		if strings.Contains(output, unsafeText) {
			t.Fatalf("conversation search output exposed %q:\n%s", unsafeText, output)
		}
	}

	if strings.Contains(output, "No results found") {
		t.Fatalf("conversation search rendered a false empty result:\n%s", output)
	}
}

func conversationSearchSocketPath(t *testing.T) string {
	t.Helper()
	socketFile, err := os.CreateTemp("/tmp", "clyde-search-refusal-*.sock")
	if err != nil {
		t.Fatalf("create daemon socket path: %v", err)
	}

	socketPath := socketFile.Name()
	if err := socketFile.Close(); err != nil {
		t.Fatalf("close daemon socket placeholder: %v", err)
	}

	if err := os.Remove(socketPath); err != nil {
		t.Fatalf("remove daemon socket placeholder: %v", err)
	}

	t.Cleanup(func() {
		if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
			t.Errorf("remove daemon socket: %v", err)
		}
	})

	return socketPath
}

// StartBrowseFixture serves an empty conversation index over a local socket.
func StartBrowseFixture(t *testing.T) {
	t.Helper()
	startConversationTestServer(
		t,
		&controlServer{
			index: conversation.NewIndex(newConversationRegistry(), config.ConversationConfig{}),
		},
	)
}

type cliTestRun func(context.Context, ...string) ([]byte, error)

func startConversationTestServer(t *testing.T, control *controlServer) {
	t.Helper()
	socketPath := conversationSearchSocketPath(t)
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen on daemon socket: %v", err)
	}

	grpcServer := grpc.NewServer()
	clydev1.RegisterClydeServiceServer(grpcServer, control)
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- grpcServer.Serve(listener)
	}()
	t.Cleanup(func() {
		grpcServer.Stop()
		select {
		case serverErr := <-serveErr:
			if serverErr != nil && !errors.Is(serverErr, grpc.ErrServerStopped) {
				t.Errorf("serve daemon gRPC: %v", serverErr)
			}
		case <-time.After(time.Second):
			t.Error("daemon gRPC server did not stop")
		}
	})

	configRoot := t.TempDir()
	configDir := filepath.Join(configRoot, "clyde")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatalf("create CLI config directory: %v", err)
	}

	configText := fmt.Sprintf("[daemon]\ngrpc_address = %q\n", "unix://"+socketPath)
	if err := os.WriteFile(
		filepath.Join(configDir, "config.toml"),
		[]byte(configText),
		0o600,
	); err != nil {
		t.Fatalf("write CLI config: %v", err)
	}

	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}
