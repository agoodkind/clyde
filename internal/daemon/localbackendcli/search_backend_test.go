package localbackendcli_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/daemon/localtest"
)

func explicitBackendSurface(surface localProofSurface, backend string) localProofSurface {
	return localProofSurface{
		name: surface.name + " backend=" + backend,
		search: func(request localProofSearchRequest) (localProofSearchOutput, error) {
			request.Backend = backend
			return surface.search(request)
		},
	}
}

func assertBackendScope(t *testing.T, surface localProofSurface, source string) {
	t.Helper()
	conversationID := localProofProviderClaude + ":" + localProofAlphaSession
	request := localProofSearchRequest{
		Query:          localProofQuery,
		ConversationID: conversationID,
		Provider:       localProofProviderClaude,
		Workspace:      localProofAlphaWorkspace,
		Roles:          localProofRoleAssistant,
		After:          "2026-07-01T12:00:00Z",
		Before:         "2026-07-01T12:00:06Z",
		Limit:          localProofMaxLimit,
	}
	result := mustLocalProofSearch(t, surface, request)
	if result.Source != source || len(result.Matches) != localProofClaudeTurns {
		t.Fatalf(
			"%s returned source %q and %d scoped matches",
			surface.name,
			result.Source,
			len(result.Matches),
		)
	}

	for _, match := range result.Matches {
		if match.Conversation.ID != conversationID || match.Role != localProofRoleAssistant {
			t.Errorf(
				"%s returned a match outside the conversation and role scope: %+v",
				surface.name,
				match,
			)
		}
	}
}

func assertBackendError(t *testing.T, surface localProofSurface, backend string, expected string) {
	t.Helper()
	_, err := surface.search(localProofSearchRequest{
		Query:   localProofQuery,
		Backend: backend,
		Limit:   localProofPageLimit,
	})
	if err == nil || !strings.Contains(err.Error(), expected) {
		t.Fatalf("%s backend %q error = %v, want %q", surface.name, backend, err, expected)
	}

	for _, forbidden := range []string{"rpc error:", "code = ", "desc = ", "daemon rpc:"} {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf(
				"%s backend %q error leaked raw RPC syntax %q: %v",
				surface.name,
				backend,
				forbidden,
				err,
			)
		}
	}
}

func seedBackendLocalIndex(t *testing.T, binaryPath string, home string, localRoot string) {
	t.Helper()
	seed, pass := startScheduledLocalProofDaemon(t, binaryPath, home, localRoot)
	pass()
	waitForLocalProofRows(t, seed)

	for _, surface := range seed.surfaces() {
		request := localProofSearchRequest{Query: localProofQuery, Limit: localProofPageLimit}
		configured := mustLocalProofSearch(t, surface, request)
		explicit := mustLocalProofSearch(t, explicitBackendSurface(surface, "local"), request)
		if configured.Source != localProofSourceLocal || explicit.Source != localProofSourceLocal ||
			!slices.Equal(
				localProofMatchKeys(configured.Matches),
				localProofMatchKeys(explicit.Matches),
			) {
			t.Fatalf(
				"%s omitted and explicit local results differ: %+v %+v",
				surface.name,
				configured,
				explicit,
			)
		}
	}

	seed.stop()
}

func TestSearchBackendCLIAndMCP(t *testing.T) {
	binaryPath := buildClydeCLI(t)
	home := writeLocalProofHome(t)
	localRoot := filepath.Join(t.TempDir(), "local-index")
	seedBackendLocalIndex(t, binaryPath, home, localRoot)
	before := localProofStoreDigests(t, localRoot)
	milvusAddress := localtest.RejectMilvusConnections(t)
	settingsPath := writeSandboxSemanticSettings(
		t,
		fmt.Sprintf("milvus_address = %q\nlocal_root = %q\n", milvusAddress, localRoot),
	)
	daemon := startLocalProofDaemon(
		t,
		binaryPath,
		home,
		"--search-enabled",
		"--semantic-settings",
		settingsPath,
	)
	assertLocalProofRawText(t, daemon)

	for _, surface := range daemon.surfaces() {
		explicit := explicitBackendSurface(surface, "local")
		assertLocalProofFilters(t, explicit, localProofSourceLocal)
		assertLocalProofPages(t, explicit, localProofSourceLocal)
		assertBackendScope(t, explicit, localProofSourceLocal)
		assertBackendError(
			t,
			surface,
			"milvus",
			"search backend milvus: conversation_search_source_unavailable",
		)
		assertBackendError(t, surface, "unknown", "invalid search backend")
		_, err := surface.search(localProofSearchRequest{
			Backend: "local",
			Limit:   localProofPageLimit,
		})
		if err == nil || !strings.Contains(err.Error(), "backend requires a query") {
			t.Fatalf("%s backend without query error = %v", surface.name, err)
		}
	}

	daemon.stop()
	if after := localProofStoreDigests(t, localRoot); !maps.Equal(before, after) {
		t.Fatal("explicit local searches changed the existing index files")
	}

	t.Run(
		"missing local index",
		func(t *testing.T) {
			missingRoot := filepath.Join(t.TempDir(), "absent-index")
			settings := writeSandboxSemanticSettings(
				t,
				fmt.Sprintf("milvus_address = %q\nlocal_root = %q\n", milvusAddress, missingRoot),
			)

			missing := startLocalProofDaemon(
				t,
				binaryPath,
				home,
				"--search-enabled",
				"--semantic-settings",
				settings,
			)
			for _, surface := range missing.surfaces() {
				assertBackendError(
					t,
					surface,
					"local",
					"search backend local: conversation_search_source_unavailable",
				)
			}

			if _, err := os.Stat(missingRoot); !os.IsNotExist(err) {
				t.Fatalf("query created the missing local index: %v", err)
			}
		},
	)

	t.Run(
		"missing collection",
		func(t *testing.T) {
			emptyRoot := t.TempDir()
			settings := writeSandboxSemanticSettings(
				t,
				fmt.Sprintf("milvus_address = %q\nlocal_root = %q\n", milvusAddress, emptyRoot),
			)

			empty := startLocalProofDaemon(
				t,
				binaryPath,
				home,
				"--search-enabled",
				"--semantic-settings",
				settings,
			)
			for _, surface := range empty.surfaces() {
				assertBackendError(
					t,
					surface,
					"local",
					"search backend local: conversation_search_source_unavailable",
				)
			}

			entries, err := os.ReadDir(emptyRoot)
			if err != nil || len(entries) != 0 {
				t.Fatalf("query changed the empty local index: entries=%v error=%v", entries, err)
			}
		},
	)
}

type mcpToolsListResponse struct {
	ID     int `json:"id"`
	Result struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]struct {
					Description string   `json:"description"`
					Enum        []string `json:"enum"`
				} `json:"properties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	} `json:"result"`
}

func TestMCPSearchSchemaAdvertisesOnlyConfiguredBackends(t *testing.T) {
	binaryPath := buildClydeCLI(t)
	home := writeLocalProofHome(t)
	localRoot := filepath.Join(t.TempDir(), "local-index")
	settingsPath := writeSandboxSemanticSettings(
		t,
		fmt.Sprintf("backend = %q\nlocal_root = %q\n", "local", localRoot),
	)
	sandboxDaemon := startLocalProofDaemon(
		t,
		binaryPath,
		home,
		"--search-enabled",
		"--semantic-settings",
		settingsPath,
	)

	command := exec.CommandContext(t.Context(), binaryPath, "mcp", "serve")
	command.Env = sandboxDaemon.environment

	var stderr bytes.Buffer
	command.Stderr = &stderr

	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatalf("open clyde mcp serve stdin: %v", err)
	}

	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatalf("open clyde mcp serve stdout: %v", err)
	}

	if err := command.Start(); err != nil {
		t.Fatalf("start clyde mcp serve: %v", err)
	}

	const listToolsRequestID = 2
	listToolsRequest := `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`
	messages := strings.Join(
		[]string{localProofInitializeRequest, localProofInitializedMessage, listToolsRequest},
		"\n",
	) + "\n"
	if _, err := stdin.Write([]byte(messages)); err != nil {
		t.Fatalf("write clyde mcp serve stdin: %v", err)
	}

	var decoded mcpToolsListResponse
	foundResponse := false
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		var candidate mcpToolsListResponse
		if err := json.Unmarshal(scanner.Bytes(), &candidate); err != nil {
			continue
		}

		if candidate.ID == listToolsRequestID {
			decoded = candidate
			foundResponse = true

			break
		}
	}

	closeErr := stdin.Close()
	waitErr := command.Wait()
	if scanner.Err() != nil || closeErr != nil || waitErr != nil {
		t.Fatalf(
			"clyde mcp serve: scan=%v close=%v wait=%v\n%s",
			scanner.Err(),
			closeErr,
			waitErr,
			stderr.String(),
		)
	}

	if !foundResponse {
		t.Fatalf("clyde mcp serve closed stdout before answering tools/list\n%s", stderr.String())
	}

	for _, tool := range decoded.Result.Tools {
		if tool.Name != "clyde_search" {
			continue
		}

		backendProp, ok := tool.InputSchema.Properties["backend"]
		if !ok {
			t.Fatal("clyde_search schema missing backend property")
		}

		if !strings.Contains(backendProp.Description, "Search backend: local.") {
			t.Fatalf(
				"backend description = %q, want local-only description",
				backendProp.Description,
			)
		}

		if strings.Contains(backendProp.Description, "milvus") {
			t.Fatalf("backend description must not mention milvus: %q", backendProp.Description)
		}

		if !slices.Equal(backendProp.Enum, []string{"local"}) {
			t.Fatalf("backend enum = %v, want [local]", backendProp.Enum)
		}

		return
	}

	t.Fatal("tools/list response missing clyde_search")
}
