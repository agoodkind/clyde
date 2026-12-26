package clitransport

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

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

	bridge, err := NewToolBridge(t.Context(), group, tools, 5*time.Second, nil)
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

	var wg sync.WaitGroup
	results := make(chan string, 2)

	for _, arg := range []string{`{"path":"a.txt"}`, `{"path":"b.txt"}`} {
		wg.Add(1)
		go func(arguments string) {
			defer wg.Done()
			payload := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_file","arguments":` + arguments + `}}`
			_, respBody := postMCP(t, bridge.EndpointURL(), bridge.AuthToken(), payload)
			results <- string(respBody)
		}(
			arg,
		)
	}

	first := <-bridge.Calls()
	second := <-bridge.Calls()
	if bridge.PendingCount() != 2 {
		t.Fatalf("PendingCount = %d, want 2", bridge.PendingCount())
	}

	delivered, err := bridge.DeliverToolResults(map[string]string{
		first.ID:  "contents-1",
		second.ID: "contents-2",
	})
	if err != nil || delivered != 2 {
		t.Fatalf("DeliverToolResults = %d %v, want 2 nil", delivered, err)
	}

	wg.Wait()
	close(results)

	combined := ""

	for res := range results {
		combined += res
	}

	if !strings.Contains(combined, "contents-1") || !strings.Contains(combined, "contents-2") {
		t.Fatalf("combined MCP results = %s, want contents-1 and contents-2", combined)
	}
}

func TestToolBridgeCancelPendingUnblocksParkedCalls(t *testing.T) {
	t.Parallel()

	group := livetrack.NewGroup(livetrack.GroupOptions{Log: nil})
	bridge, err := NewToolBridge(t.Context(), group, nil, 5*time.Second, nil)
	if err != nil {
		t.Fatalf("NewToolBridge: %v", err)
	}

	defer func() { _ = bridge.Close("test.done") }()

	respCh := make(chan string, 1)
	go func() {
		_, body := postMCP(
			t,
			bridge.EndpointURL(),
			bridge.AuthToken(),
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_file","arguments":{}}}`,
		)
		respCh <- string(body)
	}()

	<-bridge.Calls()
	bridge.CancelPending(errBridgeClosed)

	select {
	case body := <-respCh:
		if !strings.Contains(body, `"isError":true`) {
			t.Fatalf("cancelled response = %s, want isError=true", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("parked MCP call did not unblock on CancelPending")
	}
}
