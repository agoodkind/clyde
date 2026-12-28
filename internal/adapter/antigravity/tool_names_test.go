package antigravity

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

	mapper, err := buildToolNameMapper(map[string]string{"exec_command": "run_command"}, body)
	if err != nil {
		t.Fatalf("buildToolNameMapper: %v", err)
	}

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

func TestToolNameSanitizationReplacesInvalidCharsTruncatesAndRestores(t *testing.T) {
	t.Parallel()

	longName := "mcp__very-long-server-name__" + strings.Repeat("a", 50) + "_suffix"
	wantLong := longName[len(longName)-maxGeminiToolNameLength:]
	dottedName := "ns.server/tool:v1"
	wantDotted := "ns_server_tool_v1"

	body := GenerateContentRequest{
		Tools: []tool{
			{
				FunctionDeclarations: []declaration{
					{Name: longName},
					{Name: dottedName},
				},
			},
		},
		ToolConfig: &toolConfig{
			Calling: callingConfig{
				Mode:  "ANY",
				Names: []string{dottedName},
			},
		},
	}

	mapper, err := buildToolNameMapper(nil, body)
	if err != nil {
		t.Fatalf("buildToolNameMapper: %v", err)
	}

	mapper.applyToRequest(&body)

	decls := body.Tools[0].FunctionDeclarations
	if decls[0].Name != wantLong || decls[1].Name != wantDotted {
		t.Fatalf(
			"sanitized declarations = (%q, %q), want (%q, %q)",
			decls[0].Name,
			decls[1].Name,
			wantLong,
			wantDotted,
		)
	}

	if !slices.Equal(body.ToolConfig.Calling.Names, []string{wantDotted}) {
		t.Fatalf("sanitized toolConfig = %v, want [%q]", body.ToolConfig.Calling.Names, wantDotted)
	}

	if mapper.inbound(wantLong) != longName || mapper.inbound(wantDotted) != dottedName {
		t.Fatalf(
			"restored names = (%q, %q), want (%q, %q)",
			mapper.inbound(wantLong),
			mapper.inbound(wantDotted),
			longName,
			dottedName,
		)
	}
}

func TestToolNameSanitizationRejectsCollision(t *testing.T) {
	t.Parallel()

	body := GenerateContentRequest{
		Tools: []tool{
			{
				FunctionDeclarations: []declaration{
					{Name: "a.b"},
					{Name: "a/b"},
				},
			},
		},
	}

	_, err := buildToolNameMapper(nil, body)
	var invalidErr *InvalidRequestError
	if !errors.As(err, &invalidErr) {
		t.Fatalf("error = %v, want InvalidRequestError", err)
	}
}

func TestBuildGenerateContentRejectsExcessiveToolDeclarations(t *testing.T) {
	t.Parallel()

	tools := make([]openai.Tool, maxGeminiFunctionDeclarations+1)
	for i := range tools {
		tools[i] = openai.Tool{
			Type: "function",
			Function: openai.ToolFunctionSchema{
				Name:       fmt.Sprintf("tool_%d", i),
				Parameters: json.RawMessage(`{"type":"object"}`),
			},
		}
	}

	req := resolver.ResolvedRequest{
		Model: "gemini-4-neon-medium",
		OpenAI: openai.ChatRequest{
			Messages: []openai.ChatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
			Tools:    tools,
		},
	}

	_, err := BuildGenerateContent(req, false)
	var invalidErr *InvalidRequestError
	if !errors.As(err, &invalidErr) {
		t.Fatalf("error = %v, want InvalidRequestError", err)
	}
}
