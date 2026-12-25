package daemon

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	clydev1 "goodkind.io/clyde/api/clyde/v1"
	"goodkind.io/clyde/internal/conversation"
)

func TestDaemonRPCErrorOmitsRawGRPCWireSyntaxAndPreservesCode(t *testing.T) {
	t.Parallel()

	ctx := WithControlSocket(t.Context(), "/tmp/test-clyde.sock")

	t.Run(
		"failed precondition surfaces clean message",
		func(t *testing.T) {
			t.Parallel()
			cause := status.Error(
				codes.FailedPrecondition,
				"search backend milvus: conversation_search_source_unavailable: conversation search is unavailable",
			)
			err := daemonRPCError(ctx, "search conversations", cause)

			want := "search backend milvus: conversation_search_source_unavailable: conversation search is unavailable"
			if err.Error() != want {
				t.Fatalf("err.Error() = %q, want %q", err.Error(), want)
			}

			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf(
					"status.Code(err) = %v, want %v",
					status.Code(err),
					codes.FailedPrecondition,
				)
			}

			if !errors.Is(err, cause) {
				t.Fatal("errors.Is(err, cause) = false, want true")
			}
		},
	)

	t.Run(
		"unavailable omits raw transport suffix",
		func(t *testing.T) {
			t.Parallel()
			cause := status.Error(codes.Unavailable, "connection error: dial unix: no such file")
			err := daemonRPCError(ctx, "get daemon status", cause)

			if !strings.Contains(err.Error(), "clyde daemon is not running at") {
				t.Fatalf("err.Error() = %q, want daemon-not-running hint", err.Error())
			}

			for _, forbidden := range []string{"rpc error:", "code = ", "desc = ", "daemon rpc:"} {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("err.Error() leaked %q: %q", forbidden, err.Error())
				}
			}

			if status.Code(err) != codes.Unavailable {
				t.Fatalf("status.Code(err) = %v, want %v", status.Code(err), codes.Unavailable)
			}
		},
	)

	t.Run(
		"wrapped stream grpc error unwraps cleanly",
		func(t *testing.T) {
			t.Parallel()
			cause := fmt.Errorf(
				"receive conversation chunk: %w",
				status.Error(codes.NotFound, "conversation not found"),
			)
			err := daemonRPCError(ctx, "get conversation", cause)

			if err.Error() != "conversation not found" {
				t.Fatalf("err.Error() = %q, want %q", err.Error(), "conversation not found")
			}

			if status.Code(err) != codes.NotFound {
				t.Fatalf("status.Code(err) = %v, want %v", status.Code(err), codes.NotFound)
			}
		},
	)
}

func TestAvailableSearchBackendsReadsDaemonStatus(t *testing.T) {
	cases := []struct {
		name            string
		searchEnabled   bool
		backend         clydev1.SemanticBackend
		enabledBackends []clydev1.SemanticBackend
		want            []conversation.SearchBackend
	}{
		{
			name:          "local only",
			searchEnabled: true,
			backend:       clydev1.SemanticBackend_SEMANTIC_BACKEND_LOCAL,
			enabledBackends: []clydev1.SemanticBackend{
				clydev1.SemanticBackend_SEMANTIC_BACKEND_LOCAL,
			},
			want: []conversation.SearchBackend{conversation.SearchBackendLocal},
		},
		{
			name:          "milvus and local",
			searchEnabled: true,
			backend:       clydev1.SemanticBackend_SEMANTIC_BACKEND_MILVUS,
			enabledBackends: []clydev1.SemanticBackend{
				clydev1.SemanticBackend_SEMANTIC_BACKEND_MILVUS,
				clydev1.SemanticBackend_SEMANTIC_BACKEND_LOCAL,
			},
			want: []conversation.SearchBackend{
				conversation.SearchBackendMilvus,
				conversation.SearchBackendLocal,
			},
		},
		{
			name:          "search disabled",
			searchEnabled: false,
			backend:       clydev1.SemanticBackend_SEMANTIC_BACKEND_LOCAL,
			enabledBackends: []clydev1.SemanticBackend{
				clydev1.SemanticBackend_SEMANTIC_BACKEND_LOCAL,
			},
			want: []conversation.SearchBackend{},
		},
		{
			name:            "legacy single backend field fallback",
			searchEnabled:   true,
			backend:         clydev1.SemanticBackend_SEMANTIC_BACKEND_LOCAL,
			enabledBackends: nil,
			want:            []conversation.SearchBackend{conversation.SearchBackendLocal},
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				startConversationTestServer(
					t,
					&controlServer{
						runtimeStatus: func() *clydev1.GetDaemonStatusResponse {
							return &clydev1.GetDaemonStatusResponse{
								Semantic: &clydev1.SemanticStatus{
									SearchEnabled:   tc.searchEnabled,
									Backend:         tc.backend,
									EnabledBackends: tc.enabledBackends,
								},
							}
						},
					},
				)

				got, err := AvailableSearchBackends(t.Context())
				if err != nil {
					t.Fatalf("AvailableSearchBackends: %v", err)
				}

				if !slices.Equal(got, tc.want) {
					t.Fatalf("AvailableSearchBackends = %v, want %v", got, tc.want)
				}
			},
		)
	}
}
