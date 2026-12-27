package antigravity

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

func TestBuildGenerateContentWebSearchOnly(t *testing.T) {
	t.Parallel()

	req := resolver.ResolvedRequest{
		Model: "gemini-4-neon-medium",
		OpenAI: openai.ChatRequest{
			Messages:  []openai.ChatMessage{{Role: "user", Content: json.RawMessage(`"hello"`)}},
			WebSearch: &openai.WebSearchTool{},
		},
	}

	body, synthetic, err := buildGenerateContent(t.Context(), req, true)
	if err != nil {
		t.Fatalf("buildGenerateContent: %v", err)
	}

	if synthetic != "" {
		t.Fatalf("synthetic tool = %q, want empty when no function tools exist", synthetic)
	}

	raw, err := json.Marshal(body.Tools)
	if err != nil {
		t.Fatalf("marshal tools: %v", err)
	}

	if string(raw) != `[{"googleSearch":{}}]` {
		t.Fatalf("tools = %s, want [{\"googleSearch\":{}}]", raw)
	}
}

func TestBuildGenerateContentWebSearchWithFunctions(t *testing.T) {
	t.Parallel()

	req := resolver.ResolvedRequest{
		Model: "gemini-4-neon-medium",
		OpenAI: openai.ChatRequest{
			Messages: []openai.ChatMessage{{Role: "user", Content: json.RawMessage(`"hello"`)}},
			Tools: []openai.Tool{
				{
					Type: "function",
					Function: openai.ToolFunctionSchema{
						Name:       "exec_command",
						Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
					},
				},
			},
			WebSearch: &openai.WebSearchTool{},
		},
	}

	body, synthetic, err := buildGenerateContent(t.Context(), req, true)
	if err != nil {
		t.Fatalf("buildGenerateContent: %v", err)
	}

	if synthetic != "search_web" {
		t.Fatalf("synthetic tool = %q, want search_web", synthetic)
	}

	raw, err := json.Marshal(body.Tools)
	if err != nil {
		t.Fatalf("marshal tools: %v", err)
	}

	if strings.Contains(string(raw), "googleSearch") {
		t.Fatalf("combined request must not contain googleSearch: %s", raw)
	}

	if !strings.Contains(string(raw), `"name":"search_web"`) {
		t.Fatalf("combined request missing synthetic search_web declaration: %s", raw)
	}

	// Collision avoidance when client already declares search_web.
	req.OpenAI.Tools = append(
		req.OpenAI.Tools,
		openai.Tool{
			Type: "function",
			Function: openai.ToolFunctionSchema{
				Name:       "search_web",
				Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
			},
		},
	)
	_, synthetic, err = buildGenerateContent(t.Context(), req, true)
	if err != nil {
		t.Fatalf("buildGenerateContent collision: %v", err)
	}

	if synthetic != "clyde_web_search" {
		t.Fatalf("collision synthetic tool = %q, want clyde_web_search", synthetic)
	}
}

type recordingEventWriter struct {
	events []render.Event
}

func (w *recordingEventWriter) WriteEvent(event render.Event) error {
	w.events = append(w.events, event)

	return nil
}

func (w *recordingEventWriter) Flush() error { return nil }

type webSearchTestAuth struct{ token string }

func (a webSearchTestAuth) Token(context.Context) (string, error)        { return a.token, nil }
func (a webSearchTestAuth) ForceRefresh(context.Context) (string, error) { return a.token, nil }

func TestExecuteWebSearchSeparatedAndReassembled(t *testing.T) {
	t.Parallel()

	var capturedBodies []string
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}

	upstream := httptest.NewUnstartedServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			capturedBodies = append(capturedBodies, string(raw))
			w.Header().Set("Content-Type", "text/event-stream")

			switch len(capturedBodies) {
			case 1:
				// Main turn 1: model calls synthetic search_web.
				_, _ = io.WriteString(
					w,
					"data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Need to search."},{"functionCall":{"id":"call-ws-1","name":"search_web","args":{"query":"latest Go version"}},"thoughtSignature":"sig-call-1"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"thoughtsTokenCount":3,"totalTokenCount":18}}}`+"\n\n",
				)
			case 2:
				// Separate googleSearch-only subrequest.
				_, _ = io.WriteString(
					w,
					"data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"The latest Go version is Go 1.27.5."}]},"groundingMetadata":{"groundingChunks":[{"web":{"uri":"https://go.dev/dl/","title":"Go Downloads"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":6,"totalTokenCount":14}}}`+"\n\n",
				)
			case 3:
				// Resumed main turn with functionResponse.
				_, _ = io.WriteString(
					w,
					"data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Go 1.27.5 is the latest release."},{"thoughtSignature":"sig-final-1"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":7,"totalTokenCount":27}}}`+"\n\n",
				)
			default:
				t.Errorf("unexpected extra upstream call #%d", len(capturedBodies))
				w.WriteHeader(http.StatusInternalServerError)
			}
		}),
	)
	upstream.Listener = listener
	upstream.Start()
	defer upstream.Close()

	cfg := config.AdapterConfig{
		Antigravity: config.AdapterAntigravity{
			Enabled:       true,
			BaseURL:       upstream.URL,
			Project:       "test-project",
			ClientVersion: "1.2.3",
		},
	}
	backend, err := NewProvider(provider.Deps{
		Config:     cfg,
		Auth:       webSearchTestAuth{token: "test-token"},
		HTTPClient: upstream.Client(),
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	req := resolver.ResolvedRequest{
		Model:     "gemini-4-neon-medium",
		RequestID: "req-ws-1",
		OpenAI: openai.ChatRequest{
			Messages: []openai.ChatMessage{
				{Role: "user", Content: json.RawMessage(`"What is the latest Go release?"`)},
			},
			Tools: []openai.Tool{
				{
					Type: "function",
					Function: openai.ToolFunctionSchema{
						Name:       "exec_command",
						Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
					},
				},
			},
			WebSearch: &openai.WebSearchTool{},
		},
	}

	writer := &recordingEventWriter{}
	result, err := backend.Execute(t.Context(), req, writer)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}

	if len(capturedBodies) != 3 {
		t.Fatalf("upstream calls = %d, want 3", len(capturedBodies))
	}

	if strings.Contains(capturedBodies[0], "googleSearch") ||
		!strings.Contains(capturedBodies[0], `"name":"search_web"`) {
		t.Fatalf(
			"call 1 should have functionDeclarations with search_web only: %s",
			capturedBodies[0],
		)
	}

	if !strings.Contains(capturedBodies[1], `"googleSearch":{}`) ||
		strings.Contains(capturedBodies[1], "functionDeclarations") {
		t.Fatalf("call 2 should have googleSearch only: %s", capturedBodies[1])
	}

	if !strings.Contains(capturedBodies[2], "Go 1.27.5") ||
		!strings.Contains(capturedBodies[2], "https://go.dev/dl/") {
		t.Fatalf("call 3 should include grounded search result and citation: %s", capturedBodies[2])
	}

	if result.FinishReason != "stop" || result.ToolCallCount != 0 {
		t.Fatalf("result = %+v, want finish_reason=stop and 0 client tool calls", result)
	}

	if result.Usage.PromptTokens != 38 || result.Usage.TotalTokens != 59 {
		t.Fatalf("accumulated usage = %+v, want prompt=38 total=59", result.Usage)
	}

	var sawInProgress, sawCompleted, sawFinalText, sawThoughtSig bool

	for _, ev := range writer.events {
		switch typed := ev.(type) {
		case render.WebSearchCall:
			if typed.Status == "in_progress" && typed.Query == "latest Go version" {
				sawInProgress = true
			}

			if typed.Status == "completed" && typed.Query == "latest Go version" {
				sawCompleted = true
			}
		case render.TextDelta:
			if strings.Contains(typed.Text, "Go 1.27.5") {
				sawFinalText = true
			}
		case render.ReplayMetadata:
			if typed.Part.Kind == render.SyntheticThoughtSignature &&
				typed.Part.Signature == "sig-final-1" {
				sawThoughtSig = true
			}
		case render.ToolCallDelta:
			t.Fatalf("synthetic search_web call leaked to client as ToolCallDelta: %+v", typed)
		}
	}

	if !sawInProgress || !sawCompleted || !sawFinalText || !sawThoughtSig {
		t.Fatalf(
			"events missing expected items: inProgress=%v completed=%v text=%v sig=%v",
			sawInProgress,
			sawCompleted,
			sawFinalText,
			sawThoughtSig,
		)
	}
}
