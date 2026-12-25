package antigravity

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

type recordingToolEventWriter struct {
	toolNames []string
}

func (writer *recordingToolEventWriter) WriteEvent(event render.Event) error {
	delta, ok := event.(render.ToolCallDelta)
	if !ok {
		return nil
	}

	for _, call := range delta.ToolCalls {
		writer.toolNames = append(writer.toolNames, call.Function.Name)
	}

	return nil
}

func (writer *recordingToolEventWriter) Flush() error { return nil }

func TestToolNameMapSwapsMatchedToolsAndPassesThroughUnmatched(t *testing.T) {
	var gotEnvelope CodeAssistEnvelope

	server := httptest.NewTLSServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != streamGenerateContentPath {
				t.Fatalf("unexpected path %q", r.URL.Path)
			}

			if err := json.NewDecoder(r.Body).Decode(&gotEnvelope); err != nil {
				t.Fatalf("decode envelope: %v", err)
			}

			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(
				w,
				"data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":["+
					"{\"functionCall\":{\"id\":\"call-2\",\"name\":\"run_command\",\"args\":{\"cmd\":\"ls\"}}},"+
					"{\"functionCall\":{\"id\":\"call-3\",\"name\":\"custom_tool\",\"args\":{}}}"+
					"]},\"finishReason\":\"STOP\"}]}}\n\n",
			)
		}),
	)
	defer server.Close()

	backend, err := NewProvider(provider.Deps{
		Config: config.AdapterConfig{
			Antigravity: config.AdapterAntigravity{
				BaseURL:       server.URL,
				Project:       "aicode-consumers",
				ClientVersion: "1.6.4",
				ToolNameMap: map[string]string{
					"exec_command": "run_command",
					"apply_patch":  "edit_file",
				},
			},
		},
		Auth:       staticBaselineTokenAuth("test-token"),
		HTTPClient: server.Client(),
		Now:        func() time.Time { return time.Unix(1798171044, 0) },
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	req := resolver.ResolvedRequest{
		Model: "gemini-4-neon-medium",
		OpenAI: openai.ChatRequest{
			Tools: []openai.Tool{
				{
					Type: "function",
					Function: openai.ToolFunctionSchema{
						Name: "exec_command",
						Parameters: json.RawMessage(
							`{"type":"object","properties":{"cmd":{"type":"string"}}}`,
						),
					},
				},
				{
					Type: "function",
					Function: openai.ToolFunctionSchema{
						Name:       "custom_tool",
						Parameters: json.RawMessage(`{"type":"object"}`),
					},
				},
			},
			ToolChoice: json.RawMessage(`{"type":"function","function":{"name":"exec_command"}}`),
			Messages: []openai.ChatMessage{
				{Role: "user", Content: json.RawMessage(`"list files"`)},
				{
					Role: "assistant",
					ToolCalls: []openai.ToolCall{
						{
							ID:   "call-1",
							Type: "function",
							Function: openai.ToolCallFunction{
								Name:      "exec_command",
								Arguments: `{"cmd":"pwd"}`,
							},
						},
					},
				},
				{Role: "tool", ToolCallID: "call-1", Content: json.RawMessage(`"/tmp"`)},
			},
		},
	}

	writer := &recordingToolEventWriter{}
	res, err := backend.Execute(t.Context(), req, writer)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	decls := gotEnvelope.Request.Tools[0].FunctionDeclarations
	if decls[0].Name != "run_command" || decls[1].Name != "custom_tool" {
		t.Fatalf(
			"outbound declarations = (%q, %q), want (run_command, custom_tool)",
			decls[0].Name,
			decls[1].Name,
		)
	}

	if gotEnvelope.Request.ToolConfig == nil ||
		!slices.Equal(gotEnvelope.Request.ToolConfig.Calling.Names, []string{"run_command"}) {
		t.Fatalf("outbound toolConfig = %+v, want [run_command]", gotEnvelope.Request.ToolConfig)
	}

	if gotEnvelope.Request.Contents[1].Parts[0].FunctionCall.Name != "run_command" {
		t.Fatalf(
			"outbound historical functionCall = %q, want run_command",
			gotEnvelope.Request.Contents[1].Parts[0].FunctionCall.Name,
		)
	}

	if gotEnvelope.Request.Contents[2].Parts[0].FunctionResponse.Name != "run_command" {
		t.Fatalf(
			"outbound historical functionResponse = %q, want run_command",
			gotEnvelope.Request.Contents[2].Parts[0].FunctionResponse.Name,
		)
	}

	wantStreamed := []string{"exec_command", "custom_tool"}
	if !slices.Equal(writer.toolNames, wantStreamed) {
		t.Fatalf("streamed tool names = %v, want %v", writer.toolNames, wantStreamed)
	}

	if !slices.Equal(res.ToolCallNames, wantStreamed) {
		t.Fatalf("result ToolCallNames = %v, want %v", res.ToolCallNames, wantStreamed)
	}
}

func TestToolNameMapSkipsSwapWhenTargetAlreadyDeclared(t *testing.T) {
	body := GenerateContentRequest{
		Tools: []tool{
			{
				FunctionDeclarations: []declaration{
					{Name: "exec_command"},
					{Name: "run_command"},
				},
			},
		},
	}

	mapper := buildToolNameMapper(map[string]string{"exec_command": "run_command"}, body)
	mapper.applyToRequest(&body)

	decls := body.Tools[0].FunctionDeclarations
	if decls[0].Name != "exec_command" || decls[1].Name != "run_command" {
		t.Fatalf(
			"declarations after collision = (%q, %q), want unchanged",
			decls[0].Name,
			decls[1].Name,
		)
	}
}
