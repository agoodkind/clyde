package adapter

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"

	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/replay"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

func TestResponsesBodyLimit(t *testing.T) {
	const request = `{"model":"gpt-future","input":"hi"}`
	upstream := newConformanceUpstream(conformanceUsageWithReasoning)
	listeners := startConformanceServer(t, upstream)
	body := request + strings.Repeat(" ", 18_919_021-len(request))
	result := postConformance(t, listeners.openAI+"/v1/responses", body)
	if result.status != http.StatusOK {
		t.Fatalf("status %d: %s", result.status, result.body)
	}

	drainConformanceRequest(t, upstream)
}

func TestOpenAIConformanceChatRequestBodyLimit(t *testing.T) {
	const chatRequest = `{"model":"gpt-future","messages":[{"role":"user","content":"hi"}]}`

	for _, test := range []struct {
		name          string
		setting       string
		message       string
		acceptedBytes int
		limit         int
	}{
		{
			name:          "default",
			message:       "Request body exceeds the maximum size of 33554432 bytes (32 MiB).",
			acceptedBytes: 8_463_264,
			limit:         32 << 20,
		},
		{
			name:          "configured",
			setting:       "max_chat_request_body_bytes = 512\n",
			message:       "Request body exceeds the maximum size of 512 bytes.",
			acceptedBytes: 512,
			limit:         512,
		},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				loaded, err := loadChatAdapterConfig(t, test.setting)
				if err != nil {
					t.Fatalf("load global config: %v", err)
				}

				if limit := loaded.Adapter.ChatRequestBodyLimit(); limit != int64(test.limit) {
					t.Fatalf("configured body limit = %d, want %d", limit, test.limit)
				}

				cfg := baseConfig()
				cfg.MaxChatRequestBodyBytes = loaded.Adapter.MaxChatRequestBodyBytes

				upstream := newConformanceUpstream(conformanceUsageWithoutDetails)
				listeners := startConformanceServerWithConfig(t, upstream, cfg)
				url := listeners.openAI + "/v1/chat/completions"

				acceptedPadding := test.acceptedBytes - len(chatRequest)
				acceptedBody := chatRequest + strings.Repeat(" ", acceptedPadding)
				accepted := postConformance(t, url, acceptedBody)
				if accepted.status != http.StatusOK {
					t.Fatalf(
						"%d-byte request status = %d, want 200, body = %s",
						test.acceptedBytes,
						accepted.status,
						accepted.body,
					)
				}

				drainConformanceRequest(t, upstream)

				rejectedBytes := test.limit + 1
				rejectedBody := chatRequest + strings.Repeat(" ", rejectedBytes-len(chatRequest))
				rejected := postConformance(t, url, rejectedBody)
				rejection := decodeErrorEnvelope(t, rejected.body)
				if rejected.status != http.StatusBadRequest ||
					rejection.Type != "invalid_request_error" ||
					rejection.Code != "invalid_request" ||
					rejection.Message != test.message {
					t.Fatalf(
						"%d-byte request returned status %d and error %+v",
						rejectedBytes,
						rejected.status,
						rejection,
					)
				}

				requireNoUpstreamRequest(t, upstream)
			},
		)
	}
}

func TestNegativeRequestBodyLimit(t *testing.T) {
	const message = "adapter.max_chat_request_body_bytes must be zero or greater"

	_, err := loadChatAdapterConfig(t, "max_chat_request_body_bytes = -1\n")
	if err == nil || !strings.Contains(err.Error(), message) {
		t.Fatalf("load global config returned %v for a negative limit", err)
	}
}

func TestUnlimitedRequestBodies(t *testing.T) {
	loaded, err := loadChatAdapterConfig(t, "max_chat_request_body_bytes = 0\n")
	if err != nil {
		t.Fatal(err)
	}

	cfg := baseConfig()
	cfg.MaxChatRequestBodyBytes = loaded.Adapter.MaxChatRequestBodyBytes
	upstream := newConformanceUpstream(conformanceUsageWithReasoning)
	listeners := startConformanceServerWithConfig(t, upstream, cfg)
	const size = (32 << 20) + 1

	for _, test := range []struct {
		path string
		body string
	}{
		{
			"/v1/chat/completions",
			`{"model":"gpt-future","messages":[{"role":"user","content":"hi"}]}`,
		},
		{"/v1/responses", `{"model":"gpt-future","input":"hi"}`},
	} {
		body := test.body + strings.Repeat(" ", size-len(test.body))
		response := postConformance(t, listeners.openAI+test.path, body)
		if response.status != http.StatusOK {
			t.Fatalf("%s returned %d: %s", test.path, response.status, response.body)
		}

		drainConformanceRequest(t, upstream)
	}
}

func loadChatAdapterConfig(t *testing.T, setting string) (*config.Config, error) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := config.GlobalConfigPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte("[adapter]\n"+setting), 0o600); err != nil {
		t.Fatal(err)
	}

	return config.LoadGlobalOrDefault()
}

func TestCursorChatStreamSyntheticThinking(t *testing.T) {
	const request = `{"model":"gpt-thinking-test","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	const model = `
[adapter.codex]
enabled = true

[adapter.model_profiles.haiku]
contexts = [{ name = "standard", tokens = 200000 }]
max_output_tokens = 16000
reasoning_efforts = ["medium"]
default_effort = "medium"
supports_tools = true
supports_vision = true

[adapter.models.gpt-thinking-test]
provider = "codex"
wire_model = "gpt-future"
profile = "haiku"
`

	for _, test := range []struct {
		name         string
		setting      string
		modelSetting string
		visible      string
	}{
		{name: "omitted", visible: "> thinking"},
		{
			name:    "blockquote",
			setting: "synthetic_thinking_style = \"blockquote\"\n",
			visible: "> thinking",
		},
		{
			name:    "details",
			setting: "synthetic_thinking_style = \"details\"\n",
			visible: "</summary>\n\nthinking\n\n</details>",
		},
		{name: "off", setting: "synthetic_thinking_style = \"off\"\n"},
		{name: "enabled", setting: "render_synthetic_thinking = true\n", visible: "> thinking"},
		{name: "disabled", setting: "render_synthetic_thinking = false\n"},
		{
			name:         "model enables",
			setting:      "render_synthetic_thinking = false\n",
			modelSetting: "render_synthetic_thinking = true\n",
			visible:      "> thinking",
		},
		{
			name:         "model details",
			setting:      "synthetic_thinking_style = \"off\"\n",
			modelSetting: "synthetic_thinking_style = \"details\"\nrender_synthetic_thinking = false\n",
			visible:      "</summary>\n\nthinking\n\n</details>",
		},
		{
			name:         "model disables",
			setting:      "render_synthetic_thinking = true\n",
			modelSetting: "render_synthetic_thinking = false\n",
		},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				loaded, err := loadChatAdapterConfig(t, test.setting+model+test.modelSetting)
				if err != nil {
					t.Fatalf("load global config: %v", err)
				}

				cfg := baseConfig()
				cfg.RenderSyntheticThinking = loaded.Adapter.RenderSyntheticThinking
				cfg.SyntheticThinkingStyle = loaded.Adapter.SyntheticThinkingStyle
				cfg.Models["gpt-thinking-test"] = loaded.Adapter.Models["gpt-thinking-test"]
				upstream := &conformanceUpstream{
					requests: make(chan adaptercodex.HTTPTransportRequest, 1),
					reply: func(writer http.ResponseWriter) {
						writer.Header().Set("Content-Type", "text/event-stream")
						_, _ = writer.Write([]byte(codexReasoningSSEBody()))
					},
				}
				listeners := startConformanceServerWithConfig(t, upstream, cfg)
				stream := postConformance(t, listeners.cursor+"/v1/chat/completions", request)
				if stream.status != http.StatusOK {
					t.Fatalf("Cursor stream status = %d; body=%s", stream.status, stream.body)
				}

				drainConformanceRequest(t, upstream)
				content, reasoning := chatStreamText(t, stream.body)
				if reasoning != "thinking" {
					t.Errorf("reasoning_content = %q, want thinking", reasoning)
				}

				if test.visible != "" {
					if !strings.Contains(content, test.visible) ||
						!strings.HasSuffix(content, "ok") {
						t.Errorf(
							"content = %q, want %q followed by the answer",
							content,
							test.visible,
						)
					}
				} else if content != "ok" {
					t.Errorf("content = %q, want only the answer", content)
				}
			},
		)
	}
}

func chatStreamText(t *testing.T, body []byte) (string, string) {
	t.Helper()
	var content, reasoning strings.Builder

	for _, frame := range requireSingleTrailingDone(t, sseDataFrames(t, body)) {
		var chunk adapteropenai.StreamChunk
		if err := json.Unmarshal([]byte(frame), &chunk); err != nil {
			t.Fatalf("decode chat chunk: %v", err)
		}

		for _, choice := range chunk.Choices {
			content.WriteString(choice.Delta.Content)
			reasoning.WriteString(choice.Delta.ReasoningContent)
		}
	}

	visible, _, _ := replay.StripReference(content.String())

	return visible, reasoning.String()
}

func TestOpenAIConformanceChatStreamUsageOptIn(t *testing.T) {
	upstream := newConformanceUpstream(conformanceUsageWithReasoning)
	listeners := startConformanceServer(t, upstream)

	stream := postConformance(
		t,
		listeners.openAI+"/v1/chat/completions",
		`{"model":"gpt-future","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`,
	)
	if stream.status != http.StatusOK {
		t.Fatalf("stream status = %d; body=%s", stream.status, stream.body)
	}

	drainConformanceRequest(t, upstream)

	chunks := requireSingleTrailingDone(t, sseDataFrames(t, stream.body))
	for index, chunk := range chunks {
		object := decodeJSONObject(t, []byte(chunk))
		usage := requireMember(t, object, "usage")
		final := index == len(chunks)-1
		if !final {
			if string(usage) != "null" {
				t.Fatalf("chunk %d usage = %s, want null before the final chunk", index, usage)
			}

			continue
		}

		if string(requireMember(t, object, "choices")) != "[]" {
			t.Fatalf("final usage chunk choices = %s, want []", object["choices"])
		}

		var aggregate adapteropenai.Usage
		if err := json.Unmarshal(usage, &aggregate); err != nil {
			t.Fatalf("decode final usage: %v", err)
		}

		if aggregate.TotalTokens != 24 || aggregate.CompletionTokensDetails == nil ||
			aggregate.CompletionTokensDetails.ReasoningTokens != 7 {
			t.Fatalf("final usage = %s, want total 24 and reasoning 7", usage)
		}
	}
}

func TestOpenAIConformanceChatStreamWithoutUsageOptIn(t *testing.T) {
	upstream := newConformanceUpstream(conformanceUsageWithReasoning)
	listeners := startConformanceServer(t, upstream)
	body := `{"model":"gpt-future","stream":true,"messages":[{"role":"user","content":"hi"}]}`

	stream := postConformance(t, listeners.openAI+"/v1/chat/completions", body)
	if stream.status != http.StatusOK {
		t.Fatalf("stream status = %d; body=%s", stream.status, stream.body)
	}

	drainConformanceRequest(t, upstream)

	for index, chunk := range requireSingleTrailingDone(t, sseDataFrames(t, stream.body)) {
		object := decodeJSONObject(t, []byte(chunk))
		if _, present := object["usage"]; present {
			t.Fatalf("chunk %d has a usage member without include_usage: %s", index, chunk)
		}

		if string(object["choices"]) == "[]" {
			t.Fatalf("chunk %d is an aggregate usage chunk without include_usage: %s", index, chunk)
		}
	}

	// The Cursor listener still sends usage on the finish chunk and on a
	// separate usage chunk.
	cursor := postConformance(t, listeners.cursor+"/v1/chat/completions", body)
	if cursor.status != http.StatusOK {
		t.Fatalf("cursor stream status = %d; body=%s", cursor.status, cursor.body)
	}

	drainConformanceRequest(t, upstream)
	cursorUsageChunks := 0

	for _, chunk := range requireSingleTrailingDone(t, sseDataFrames(t, cursor.body)) {
		usage := requireMember(t, decodeJSONObject(t, []byte(chunk)), "usage")
		if string(usage) == "null" {
			continue
		}

		cursorUsageChunks++
		details := decodeJSONObject(t, usage)
		if string(details["completion_tokens_details"]) != `{"reasoning_tokens":7}` ||
			string(
				details["prompt_tokens_details"],
			) != `{"cached_tokens":3,"cache_write_tokens":2}` {
			t.Fatalf("Cursor stream did not preserve usage: %s", usage)
		}
	}

	if cursorUsageChunks != 2 {
		t.Fatalf(
			"cursor stream usage chunks = %d, want the finish chunk and the usage chunk",
			cursorUsageChunks,
		)
	}
}

func TestOpenAIConformanceChatRejectsFieldsBeforeProviderRequest(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantCode  string
		wantParam string
	}{
		{
			name:      "provider ignores temperature",
			body:      `{"model":"gpt-future","temperature":0.2,"messages":[{"role":"user","content":"hi"}]}`,
			wantCode:  "unsupported_parameter",
			wantParam: "temperature",
		},
		{
			name:      "unknown field",
			body:      `{"model":"gpt-future","vendor_only_field":true,"messages":[{"role":"user","content":"hi"}]}`,
			wantCode:  "unknown_parameter",
			wantParam: "vendor_only_field",
		},
		{
			name:      "stream options without stream",
			body:      `{"model":"gpt-future","stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`,
			wantCode:  "invalid_parameter",
			wantParam: "stream_options",
		},
		{
			name:      "documented field without a provider path",
			body:      `{"model":"gpt-future","verbosity":"low","messages":[{"role":"user","content":"hi"}]}`,
			wantCode:  "unsupported_parameter",
			wantParam: "verbosity",
		},
	}
	for _, test := range tests {
		t.Run(
			test.name,
			func(t *testing.T) {
				upstream := newConformanceUpstream(conformanceUsageWithoutDetails)
				listeners := startConformanceServer(t, upstream)

				rejected := postConformance(t, listeners.openAI+"/v1/chat/completions", test.body)
				rejection := decodeErrorEnvelope(t, rejected.body)
				if rejected.status != http.StatusBadRequest ||
					rejection.Type != "invalid_request_error" ||
					rejection.Code != test.wantCode ||
					rejection.Param != test.wantParam {
					t.Fatalf(
						"OpenAI listener = %d %+v, want 400 %s for %s",
						rejected.status,
						rejection,
						test.wantCode,
						test.wantParam,
					)
				}

				requireNoUpstreamRequest(t, upstream)

				// The Cursor listener accepts the same request and sends it to
				// Codex.
				cursor := postConformance(t, listeners.cursor+"/v1/chat/completions", test.body)
				if cursor.status != http.StatusOK {
					t.Fatalf("Cursor listener status = %d; body=%s", cursor.status, cursor.body)
				}

				drainConformanceRequest(t, upstream)
			},
		)
	}
}

func TestOpenAIConformanceChatMidStreamFailure(t *testing.T) {
	upstream := &conformanceUpstream{
		requests: make(chan adaptercodex.HTTPTransportRequest, 4),
		reply: func(writer http.ResponseWriter) {
			writer.Header().Set("Content-Type", "text/event-stream")
			_, _ = writer.Write(
				[]byte(
					"event: response.output_text.delta\n" +
						"data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n" +
						"event: response.failed\n" +
						"data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp-conformance\",\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"upstream stopped midstream\"}}}\n\n",
				),
			)
		},
	}
	listeners := startConformanceServer(t, upstream)
	body := `{"model":"gpt-future","stream":true,"messages":[{"role":"user","content":"hi"}]}`

	for _, listener := range []struct {
		name     string
		baseURL  string
		wantType string
	}{
		{name: "openai", baseURL: listeners.openAI, wantType: "server_error"},
		{name: "cursor", baseURL: listeners.cursor, wantType: "invalid_request_error"},
	} {
		stream := postConformance(t, listener.baseURL+"/v1/chat/completions", body)
		drainConformanceRequest(t, upstream)
		if stream.status != http.StatusOK {
			t.Fatalf("%s stream status = %d; body=%s", listener.name, stream.status, stream.body)
		}

		frames := requireSingleTrailingDone(t, sseDataFrames(t, stream.body))
		errorFrame := decodeJSONObject(t, []byte(frames[len(frames)-1]))
		failure := decodeErrorEnvelope(t, []byte(frames[len(frames)-1]))
		if _, present := errorFrame["error"]; !present || failure.Type != listener.wantType {
			t.Fatalf(
				"%s final frame = %s, want an error with type %s",
				listener.name,
				frames[len(frames)-1],
				listener.wantType,
			)
		}
	}
}

func TestOpenAIConformanceChatReportsCodexPolicyRejectionMidStream(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var upstreamRequests atomic.Int32
	upstream := newLoopbackHTTPServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/backend-api/wham/usage" {
				_, _ = w.Write([]byte(`{}`))

				return
			}

			connection, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Errorf("upgrade upstream connection: %v", err)

				return
			}

			defer func() { _ = connection.Close() }()

			if _, _, err := connection.ReadMessage(); err != nil {
				t.Errorf("read upstream request: %v", err)

				return
			}

			upstreamRequests.Add(1)

			for _, event := range []string{
				`{"type":"response.output_text.delta","delta":"partial"}`,
				`{"type":"error","error":{"message":"Invalid prompt: your prompt was flagged as potentially violating our usage policy. Please try again with a different prompt: https://example.invalid/policy"}}`,
			} {
				if err := connection.WriteMessage(
					websocket.TextMessage,
					[]byte(event),
				); err != nil {
					t.Errorf("write upstream event: %v", err)

					return
				}
			}
		}),
	)
	cfg := baseConfig()
	addTestCodexModel(&cfg)
	cfg.Codex.BaseURL = upstream.URL + "/backend-api/codex/responses"
	cfg.Codex.WebsocketEnabled = true

	server, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{
			GetAuth:    func(adapterresolver.ProviderID) adapterprovider.AuthLookup { return routingTestAuth{} },
			ReplyStore: testReplyStore(t),
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("create adapter: %v", err)
	}

	openAI, _ := startRoutingListeners(t, server)
	stream := postConformance(
		t,
		openAI+"/v1/chat/completions",
		`{"model":"gpt-5.4","stream":true,"messages":[{"role":"user","content":"hello"}]}`,
	)
	if stream.status != http.StatusOK ||
		!strings.Contains(string(stream.body), `"content":"partial"`) {
		t.Fatalf("expected a stream with a partial response, got %d %s", stream.status, stream.body)
	}

	frames := requireSingleTrailingDone(t, sseDataFrames(t, stream.body))
	failure := decodeErrorEnvelope(t, []byte(frames[len(frames)-1]))
	if failure.Type != "invalid_request_error" || failure.Code != "upstream_policy_rejected" ||
		!strings.HasPrefix(failure.Message, "Codex rejected the prompt under its usage policy.") ||
		strings.Contains(failure.Message, "example.invalid") {
		t.Fatalf("expected policy rejection, got %+v", failure)
	}

	if failure.Clyde == nil || failure.Clyde.RequestID == "" {
		t.Fatalf("expected Clyde request ID, got %+v", failure)
	}

	if count := upstreamRequests.Load(); count != 1 {
		t.Fatalf("upstream received %d requests, want 1", count)
	}
}

func TestOpenAIConformanceChatAcceptsDocumentedDefaults(t *testing.T) {
	upstream := newConformanceUpstream(conformanceUsageWithoutDetails)
	listeners := startConformanceServer(t, upstream)
	body := `{"model":"gpt-future","temperature":1,"top_p":1,"n":1,"presence_penalty":0,"frequency_penalty":0,"logprobs":false,"store":false,"tool_choice":"auto","user":"caller","prompt_cache_key":"cache","messages":[{"role":"user","content":"hi"}]}`
	accepted := postConformance(t, listeners.openAI+"/v1/chat/completions", body)
	if accepted.status != http.StatusOK {
		t.Fatalf("default-valued request status = %d; body=%s", accepted.status, accepted.body)
	}

	drainConformanceRequest(t, upstream)
}

func TestOpenAIConformanceChatSendsStructuredFormatToCodex(t *testing.T) {
	upstream := newConformanceUpstream(conformanceUsageWithoutDetails)
	listeners := startConformanceServer(t, upstream)
	body := `{"model":"gpt-future","messages":[{"role":"user","content":"Return a result"}],"response_format":{"type":"json_schema","json_schema":{"name":"result","strict":true,"schema":{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}}}}`

	openAI := postConformance(t, listeners.openAI+"/v1/chat/completions", body)
	if openAI.status != http.StatusOK {
		t.Fatalf("OpenAI status = %d; body=%s", openAI.status, openAI.body)
	}

	request := drainConformanceRequest(t, upstream)
	var text struct {
		Format struct {
			Type   string          `json:"type"`
			Name   string          `json:"name"`
			Strict bool            `json:"strict"`
			Schema json.RawMessage `json:"schema"`
		} `json:"format"`
	}
	if err := json.Unmarshal(request.Text, &text); err != nil {
		t.Fatalf("decode upstream text format: %v", err)
	}

	if text.Format.Type != "json_schema" || text.Format.Name != "result" || !text.Format.Strict ||
		!json.Valid(text.Format.Schema) {
		t.Fatalf("upstream text format = %s", request.Text)
	}

	cursor := postConformance(t, listeners.cursor+"/v1/chat/completions", body)
	if cursor.status != http.StatusOK {
		t.Fatalf("Cursor status = %d; body=%s", cursor.status, cursor.body)
	}

	if cursorRequest := drainConformanceRequest(t, upstream); string(cursorRequest.Text) != string(
		request.Text,
	) {
		t.Fatalf("Cursor upstream text format = %s, want %s", cursorRequest.Text, request.Text)
	}
}
