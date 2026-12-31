package antigravity

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

func TestMixedSearchReplaysBothResultsWithOriginalSignature(t *testing.T) {
	t.Parallel()

	var requests int
	transport := streamTransport(func(r *http.Request) (*http.Response, error) {
		requests++
		var envelope CodeAssistEnvelope
		if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
			t.Fatal(err)
		}

		parts := `{"functionCall":{"id":"search","name":"search_web","args":{"query":"color"}},"thoughtSignature":"signed-search"},{"functionCall":{"id":"local","name":"lookup","args":{}}}`
		if requests == 2 {
			if len(envelope.Request.Tools) != 1 || envelope.Request.Tools[0].GoogleSearch == nil {
				t.Fatal("expected a Google Search request")
			}

			parts = `{"text":"blue"}`
		}

		body := "data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[` + parts + `]},"finishReason":"STOP"}]}}` + "\n\n"

		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})
	backend, err := NewProvider(provider.Deps{
		Config: config.AdapterConfig{
			Antigravity: config.AdapterAntigravity{
				Enabled:       true,
				BaseURL:       "https://localhost",
				Project:       "test-project",
				ClientVersion: "1.2.3",
			},
		},
		Auth:       webSearchTestAuth{token: "test-token"},
		HTTPClient: &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatal(err)
	}

	req := resolver.ResolvedRequest{
		Model:     "gemini-fixture",
		RequestID: "mixed",
		Responses: new(openai.ResponsesRequest),
		OpenAI: openai.ChatRequest{
			Messages: []openai.ChatMessage{
				{Role: "user", Content: json.RawMessage(`"Compare colors"`)},
			},
			Tools: []openai.Tool{
				{
					Type: "function",
					Function: openai.ToolFunctionSchema{
						Name:       "lookup",
						Parameters: json.RawMessage(`{"type":"object"}`),
					},
				},
			},
			WebSearch: new(openai.WebSearchTool),
		},
	}
	writer := new(recordingEventWriter)
	result, err := backend.Execute(t.Context(), req, writer)
	if err != nil {
		t.Fatal(err)
	}

	if requests != 2 || result.ToolCallCount != 1 {
		t.Fatalf(
			"got %d requests and %d client calls, want one generation, one search and one client call",
			requests,
			result.ToolCallCount,
		)
	}

	reply := openai.ChatMessage{Role: "assistant"}

	for _, event := range writer.events {
		switch e := event.(type) {
		case render.ToolCallDelta:
			reply.ToolCalls = append(reply.ToolCalls, e.ToolCalls...)
		case render.ReplayMetadata:
			reply.ReplayParts = append(reply.ReplayParts, e.Part)
		}
	}

	if len(reply.ToolCalls) != 1 || reply.ToolCalls[0].Function.Name != "lookup" {
		t.Fatal("the client must run only lookup")
	}

	var projection openai.InputProjection
	if err := projection.Read(
		json.RawMessage(
			`[{"type":"web_search_call","id":"search","action":{"type":"search","query":"color"}}]`,
		),
	); err != nil {
		t.Fatal(err)
	}

	req.OpenAI.Messages = append(req.OpenAI.Messages, projection.Messages...)
	req.OpenAI.Messages = append(
		req.OpenAI.Messages,
		reply,
		openai.ChatMessage{Role: "tool", ToolCallID: "local", Content: json.RawMessage(`"red"`)},
	)
	body, err := BuildGenerateContent(req, true)
	if err != nil {
		t.Fatal(err)
	}

	if len(body.Contents) != 3 {
		t.Fatalf("expected a prompt, calls and results, got %d entries", len(body.Contents))
	}

	calls, results := body.Contents[1].Parts, body.Contents[2].Parts
	if len(calls) != 2 || calls[0].FunctionCall.ID != "search" ||
		calls[0].ThoughtSignature != "signed-search" ||
		calls[1].FunctionCall.ID != "local" ||
		calls[1].ThoughtSignature != "" {
		t.Fatal("Gemini must receive the original signed search before the unsigned lookup")
	}

	if len(results) != 2 || results[0].FunctionResponse.ID != "search" ||
		results[0].FunctionResponse.Response.Output != "blue" ||
		results[1].FunctionResponse.ID != "local" ||
		results[1].FunctionResponse.Response.Output != "red" {
		t.Fatal("Gemini must receive both results with their original call IDs")
	}
}
