package clidriver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/antigravity"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

type sliceEventWriter struct {
	events []render.Event
}

func (w *sliceEventWriter) WriteEvent(event render.Event) error {
	w.events = append(w.events, event)

	return nil
}

func (w *sliceEventWriter) Flush() error { return nil }

func TestDriverBridgesToolCallRoundTripAndReloadHistoryReplay(t *testing.T) {
	t.Parallel()

	var mcpURL, mcpAuth string
	promptsSeen := make(chan string, 4)

	spawnMock := func(_ context.Context) (*ACPClient, error) {
		clientIn, serverOut := io.Pipe()
		clientOut, serverIn := io.Pipe()
		client := NewACPClient(serverIn, clientIn)

		go func() {
			defer func() { _ = serverOut.Close() }()
			scanner := bufio.NewScanner(clientOut)
			writeLine := func(v string) {
				_, _ = io.WriteString(serverOut, v+"\n")
			}

			for scanner.Scan() {
				var req rpcEnvelope
				if err := json.Unmarshal([]byte(scanner.Text()), &req); err != nil {
					continue
				}

				switch req.Method {
				case "initialize":
					writeLine(
						`{"jsonrpc":"2.0","id":` + string(
							req.ID,
						) + `,"result":{"protocolVersion":1}}`,
					)
				case "authenticate":
					writeLine(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{}}`)
				case "session/new":
					var p acpSessionNewParams
					_ = json.Unmarshal(req.Params, &p)
					if len(p.MCPServers) > 0 {
						mcpURL = p.MCPServers[0].URL
						if len(p.MCPServers[0].Headers) > 0 {
							mcpAuth = p.MCPServers[0].Headers[0].Value
						}
					}

					writeLine(
						`{"jsonrpc":"2.0","id":` + string(
							req.ID,
						) + `,"result":{"sessionId":"sess-bridge"}}`,
					)
				case "session/set_config_option":
					writeLine(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{}}`)
				case "session/prompt":
					idRaw := string(req.ID)
					var p acpSessionPromptParams
					_ = json.Unmarshal(req.Params, &p)
					promptText := ""

					for _, blk := range p.Prompt {
						promptText += blk.Text
					}

					promptsSeen <- promptText

					go func() {
						if mcpURL != "" && !strings.Contains(promptText, "[tool_result") {
							mcpReq, _ := http.NewRequestWithContext(
								context.Background(),
								http.MethodPost,
								mcpURL,
								bytes.NewBufferString(
									`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"notes.txt"}}}`,
								),
							)
							mcpReq.Header.Set("Authorization", mcpAuth)
							mcpReq.Header.Set("Content-Type", "application/json")
							resp, err := http.DefaultClient.Do(mcpReq)
							if err == nil {
								body, _ := io.ReadAll(resp.Body)
								_ = resp.Body.Close()
								writeLine(
									`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-bridge","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"after-tool:` + strings.ReplaceAll(
										string(body),
										`"`,
										`'`,
									) + `"}}}}`,
								)
							}
						} else {
							writeLine(
								`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-bridge","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"replayed-ok"}}}}`,
							)
						}

						writeLine(
							`{"jsonrpc":"2.0","id":` + idRaw + `,"result":{"stopReason":"end_turn","_meta":{"antigravity":{"turnUsage":{"inputTokens":12,"outputTokens":4,"totalTokens":16}}}}}`,
						)
					}()
				}
			}
		}()

		return client, nil
	}

	driver, err := NewDriver(DriverDeps{
		Config: config.AdapterAntigravity{
			Enabled:   true,
			Transport: config.AdapterTransportCLI,
		},
		Supervisor:  nil,
		Group:       nil,
		Logger:      nil,
		SpawnClient: spawnMock,
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}

	defer func() { _ = driver.Close(t.Context()) }()

	var req resolver.ResolvedRequest
	req.Provider = resolver.ProviderAntigravity
	req.Model = "gemini-fixture"
	req.RequestID = "req-1"
	req.Cursor.ConversationID = "conv-bridge-1"
	req.OpenAI.Tools = []adapteropenai.Tool{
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
	req.OpenAI.Messages = []adapteropenai.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"read notes.txt"`)},
	}

	writer1 := &sliceEventWriter{}
	res1, err := driver.Execute(t.Context(), req, writer1)
	if err != nil {
		t.Fatalf("Execute turn 1: %v", err)
	}

	if res1.FinishReason != "tool_calls" || res1.ToolCallCount != 1 {
		t.Fatalf("turn 1 result = %+v, want finish_reason=tool_calls count=1", res1)
	}

	collected1 := render.CollectMessage(writer1.events)
	if len(collected1.ToolCalls) != 1 || collected1.ToolCalls[0].Function.Name != "read_file" {
		t.Fatalf("turn 1 tool calls = %+v", collected1.ToolCalls)
	}

	// Turn 2 delivers the tool result to the parked MCP bridge.
	req2 := req
	req2.RequestID = "req-2"
	req2.OpenAI.Messages = []adapteropenai.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"read notes.txt"`)},
		{Role: "assistant", Content: json.RawMessage(`""`), ToolCalls: collected1.ToolCalls},
		{
			Role:       "tool",
			ToolCallID: collected1.ToolCalls[0].ID,
			Content:    json.RawMessage(`"file-body-42"`),
		},
	}

	writer2 := &sliceEventWriter{}
	res2, err := driver.Execute(t.Context(), req2, writer2)
	if err != nil {
		t.Fatalf("Execute turn 2: %v", err)
	}

	if res2.FinishReason != "stop" || res2.Usage.TotalTokens != 16 {
		t.Fatalf("turn 2 result = %+v, want stop and total_tokens=16", res2)
	}

	collected2 := render.CollectMessage(writer2.events)
	if !strings.Contains(collected2.Text, "file-body-42") {
		t.Fatalf("turn 2 text = %q, want file-body-42", collected2.Text)
	}

	// Simulate daemon reload: fresh driver receives turn 2 with no parked bridge
	// and replays full history cleanly.
	freshDriver, err := NewDriver(DriverDeps{
		Config: config.AdapterAntigravity{
			Enabled:   true,
			Transport: config.AdapterTransportCLI,
		},
		Supervisor:  nil,
		Group:       nil,
		Logger:      nil,
		SpawnClient: spawnMock,
	})
	if err != nil {
		t.Fatalf("NewDriver fresh: %v", err)
	}

	defer func() { _ = freshDriver.Close(t.Context()) }()

	writer3 := &sliceEventWriter{}
	res3, err := freshDriver.Execute(t.Context(), req2, writer3)
	if err != nil {
		t.Fatalf("Execute after reload: %v", err)
	}

	if res3.FinishReason != "stop" || render.CollectMessage(writer3.events).Text != "replayed-ok" {
		t.Fatalf("reload result = %+v text = %q", res3, render.CollectMessage(writer3.events).Text)
	}
}

func TestDriverReturnsUpstreamUnavailableWhenWorkerCrashes(t *testing.T) {
	t.Parallel()

	driver, err := NewDriver(DriverDeps{
		Config:     config.AdapterAntigravity{Enabled: true, Transport: config.AdapterTransportCLI},
		Supervisor: nil,
		Group:      nil,
		Logger:     nil,
		SpawnClient: func(_ context.Context) (*ACPClient, error) {
			clientIn, serverOut := io.Pipe()
			serverInReader, serverIn := io.Pipe()
			_ = serverOut.Close()
			_ = serverInReader.Close()

			return NewACPClient(serverIn, clientIn), nil
		},
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}

	defer func() { _ = driver.Close(t.Context()) }()

	var req resolver.ResolvedRequest
	req.Provider = resolver.ProviderAntigravity
	req.Model = "gemini-fixture"
	req.RequestID = "req-crash"
	req.OpenAI.Messages = []adapteropenai.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
	}

	_, execErr := driver.Execute(t.Context(), req, &sliceEventWriter{})
	var upstream *antigravity.UpstreamError
	if !errors.As(execErr, &upstream) || upstream.Status != http.StatusServiceUnavailable {
		t.Fatalf("crash err = %v, want 503 antigravity.UpstreamError", execErr)
	}
}
