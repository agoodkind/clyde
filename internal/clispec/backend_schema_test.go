package clispec

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/audit"
	conv "goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/mcpserver"
)

type listToolsRPCResponse struct {
	Result struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]struct {
					Type        string   `json:"type"`
					Description string   `json:"description"`
					Enum        []string `json:"enum"`
				} `json:"properties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	} `json:"result"`
}

func TestSearchBackendListTransformRestrictsMCPSchema(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		backends        []conv.SearchBackend
		lookupErr       error
		wantDescContain string
		wantDescExclude string
		wantEnum        []string
	}{
		{
			name:            "local only hides milvus",
			backends:        []conv.SearchBackend{conv.SearchBackendLocal},
			lookupErr:       nil,
			wantDescContain: "Search backend: local.",
			wantDescExclude: "milvus",
			wantEnum:        []string{"local"},
		},
		{
			name: "milvus and local advertises both",
			backends: []conv.SearchBackend{
				conv.SearchBackendMilvus,
				conv.SearchBackendLocal,
			},
			lookupErr:       nil,
			wantDescContain: "Search backend: milvus or local.",
			wantDescExclude: "",
			wantEnum:        []string{"milvus", "local"},
		},
		{
			name:            "no enabled backends omits enum and backend names",
			backends:        []conv.SearchBackend{},
			lookupErr:       nil,
			wantDescContain: "No indexed search backend is currently enabled",
			wantDescExclude: "milvus",
			wantEnum:        nil,
		},
		{
			name:            "lookup error preserves static schema",
			backends:        nil,
			lookupErr:       errors.New("daemon unavailable"),
			wantDescContain: "Search backend: milvus or local.",
			wantDescExclude: "",
			wantEnum:        nil,
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				srv := mcpserver.NewServer(
					audit.RotationConfig{
						MaxSizeMB:  0,
						MaxBackups: 0,
						MaxAgeDays: 0,
						Compress:   false,
					},
					mcpserver.WithToolListTransform(
						searchBackendListTransform(
							func(context.Context) ([]conv.SearchBackend, error) {
								return tc.backends, tc.lookupErr
							},
						),
					),
				)
				RenderMCP(NewConversationRegistry(), srv.MCPServer())

				rawResp := srv.MCPServer().HandleMessage(
					t.Context(),
					json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`),
				)
				encoded, err := json.Marshal(rawResp)
				if err != nil {
					t.Fatalf("marshal tools/list response: %v", err)
				}

				var decoded listToolsRPCResponse
				if err := json.Unmarshal(encoded, &decoded); err != nil {
					t.Fatalf("unmarshal tools/list response: %v\n%s", err, encoded)
				}

				found := false

				for _, tool := range decoded.Result.Tools {
					if tool.Name != "clyde_search" {
						continue
					}

					found = true
					backendProp, ok := tool.InputSchema.Properties["backend"]
					if !ok {
						t.Fatalf("clyde_search schema missing backend property: %s", encoded)
					}

					if !strings.Contains(backendProp.Description, tc.wantDescContain) {
						t.Fatalf(
							"backend description = %q, want substring %q",
							backendProp.Description,
							tc.wantDescContain,
						)
					}

					if tc.wantDescExclude != "" &&
						strings.Contains(backendProp.Description, tc.wantDescExclude) {
						t.Fatalf(
							"backend description = %q, must not contain %q",
							backendProp.Description,
							tc.wantDescExclude,
						)
					}

					if !slices.Equal(backendProp.Enum, tc.wantEnum) {
						t.Fatalf("backend enum = %v, want %v", backendProp.Enum, tc.wantEnum)
					}
				}

				if !found {
					t.Fatalf("tools/list response missing clyde_search: %s", encoded)
				}
			},
		)
	}
}
