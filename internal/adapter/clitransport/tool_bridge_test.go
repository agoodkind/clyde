package clitransport

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/livetrack"
)

func postMCP(t *testing.T, url string, token string, payload string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		url,
		bytes.NewBufferString(payload),
	)
	if err != nil {
		t.Fatalf("new MCP request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post MCP: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read MCP response: %v", err)
	}

	return resp.StatusCode, body
}

func TestToolBridgeListsToolsAndBridgesParallelCalls(t *testing.T) {
	t.Parallel()

	group := livetrack.NewGroup(livetrack.GroupOptions{Log: nil})
	tools := []adapteropenai.Tool{
		{
			Type: "function",
			Function: adapteropenai.ToolFunctionSchema{
				Name:        "read_file",
				Description: "Read a file",
				Parameters: json.RawMessage(
					`{"type":"object","properties":{"path":{"type":"string"}}}`,
				),
			},
			Format: nil,
		},
	}

	bridge, err := NewSupervisor(group, nil).NewToolBridge(t.Context(), tools)
	if err != nil {
		t.Fatalf("NewToolBridge: %v", err)
	}

	defer func() { _ = bridge.Close("test.done") }()

	if !strings.HasPrefix(bridge.EndpointURL(), "http://[::1]:") {
		t.Fatalf("EndpointURL = %q, want IPv6 loopback", bridge.EndpointURL())
	}

	status, _ := postMCP(
		t,
		bridge.EndpointURL(),
		"wrong-token",
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
	)
	if status != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d, want 401", status)
	}

	status, body := postMCP(
		t,
		bridge.EndpointURL(),
		bridge.AuthToken(),
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
	)
	if status != http.StatusOK || !strings.Contains(string(body), `"name":"read_file"`) {
		t.Fatalf("tools/list = %d %s", status, body)
	}

	_, body = postMCP(
		t,
		bridge.EndpointURL(),
		bridge.AuthToken(),
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"undeclared"}}`,
	)
	if !strings.Contains(string(body), "tool was not declared") {
		t.Fatalf("unexpected tool error %s", body)
	}

	finished := make(chan bool, 2)

	for _, arg := range []string{"a.txt", "b.txt"} {
		req, err := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			bridge.EndpointURL(),
			strings.NewReader(
				`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"`+arg+`"}}}`,
			),
		)
		if err != nil {
			t.Fatal(err)
		}

		req.Header.Set("Authorization", "Bearer "+bridge.AuthToken())
		go func() {
			response, err := http.DefaultClient.Do(req)
			if err == nil {
				response.Body.Close()
			}

			finished <- err != nil
		}()
	}

	first := <-bridge.Calls()
	second := <-bridge.Calls()
	if first.ID == second.ID || first.Function.Arguments == second.Function.Arguments {
		t.Fatalf("calls lack distinct IDs and arguments %+v %+v", first, second)
	}

	if err := bridge.Close("request.done"); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if !<-finished {
			t.Fatal("tool server returned a local result")
		}
	}
}
