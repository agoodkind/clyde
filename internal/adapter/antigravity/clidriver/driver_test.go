package clidriver

import (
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

func TestDriverEndsSessionAtToolCallAndReplaysCallerHistory(t *testing.T) {
	t.Parallel()
	prompts := make(chan recordedPrompt, 2)
	cancelled := make(chan string, 2)
	driver, err := NewDriver(DriverDeps{
		SpawnClient: func(context.Context) (*ACPClient, error) {
			return recordPrompts(t, prompts, cancelled, "end_turn"), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer driver.Close(t.Context())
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
	if res1.Usage.TotalTokens != 12 || collected1.Text != "" {
		t.Fatalf("tool update changed usage or added text: %+v, %q", res1.Usage, collected1.Text)
	}

	if len(collected1.ToolCalls) != 1 || collected1.ToolCalls[0].Function.Name != "read_file" {
		t.Fatalf("turn 1 tool calls = %+v", collected1.ToolCalls)
	}

	first := <-prompts
	select {
	case id := <-cancelled:
		if id != first.turn.SessionID {
			t.Fatalf("canceled unrelated session %s", id)
		}
	default:
		t.Fatal("session still active after tool call")
	}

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

	second := <-prompts
	if len(second.closed) != 1 || second.closed[0] != first.turn.SessionID ||
		second.turn.SessionID == first.turn.SessionID {
		t.Fatalf("unexpected session after tool call %+v", second)
	}

	blocks := second.turn.Prompt
	callID := collected1.ToolCalls[0].ID
	if len(blocks) != 4 ||
		!strings.Contains(blocks[3].Text, "already executed") ||
		!strings.Contains(blocks[1].Text, "[tool_call id="+callID+" name=read_file") ||
		!strings.Contains(
			blocks[2].Text,
			"[tool_result id="+callID+" name=read_file]\nfile-body-42\n[/tool_result]",
		) {
		t.Fatalf("unexpected tool history %+v", blocks)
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
