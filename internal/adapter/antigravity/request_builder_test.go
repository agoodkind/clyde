package antigravity_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/resolver"
)

func TestBuildGenerateContent(t *testing.T) {
	tests := []struct {
		name, input, expected string
		budget                int
		level                 resolver.Effort
		thinkingLevel         string
		include               bool
	}{
		{
			name:     "roles and tool round trip",
			input:    `{"messages":[{"role":"system","content":"policy"},{"role":"developer","content":"tone"},{"role":"user","content":"start"},{"role":"assistant","content":"checking","tool_calls":[{"type":"function","id":"lookup-1","function":{"name":"lookup","arguments":"{\"id\":7}"}}]},{"role":"tool","tool_call_id":"lookup-1","content":"done"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"tool_choice":{"type":"function","function":{"name":"lookup"}}}`,
			expected: `{"systemInstruction":{"role":"user","parts":[{"text":"policy"},{"text":"tone"}]},"contents":[{"role":"user","parts":[{"text":"start"}]},{"role":"model","parts":[{"text":"checking"},{"functionCall":{"id":"lookup-1","name":"lookup","args":{"id":7}},"thoughtSignature":"skip_thought_signature_validator"}]},{"role":"user","parts":[{"functionResponse":{"id":"lookup-1","name":"lookup","response":{"output":"done"}}}]}],"tools":[{"functionDeclarations":[{"name":"lookup","parameters":{"type":"OBJECT"}}]}],"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["lookup"]}}}`,
		},
		{
			name:     "ordered parallel results and a follow-up",
			input:    `{"messages":[{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"one","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"two","arguments":"{}"}}]},{"role":"tool","tool_call_id":"b","content":[{"type":"text","text":"B"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AQ=="}}]},{"role":"tool","tool_call_id":"a","content":"A"},{"role":"user","content":"next"}]}`,
			expected: `{"contents":[{"role":"model","parts":[{"functionCall":{"id":"a","name":"one","args":{}},"thoughtSignature":"skip_thought_signature_validator"},{"functionCall":{"id":"b","name":"two","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"id":"b","name":"two","response":{"output":"B"}}},{"inlineData":{"mimeType":"image/png","data":"AQ=="}},{"functionResponse":{"id":"a","name":"one","response":{"output":"A"}}}]},{"role":"user","parts":[{"text":"next"}]}]}`,
		},
		{
			name:     "image and schema",
			input:    `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AQ=="}}]}],"tool_choice":"none","max_tokens":32,"temperature":0,"top_p":0.8,"stop":"end","response_format":{"type":"json_schema","json_schema":{"schema":{"type":"array"}}}}`,
			expected: `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"AQ=="}}]}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}},"generationConfig":{"maxOutputTokens":32,"stopSequences":["end"],"temperature":0,"topP":0.8,"responseMimeType":"application/json","responseJsonSchema":{"type":"array"}}}`,
		},
		{
			name:          "catalog thinking level",
			level:         "HIGH",
			thinkingLevel: "HIGH",
			include:       true,
			input:         `{"tool_choice":"auto"}`,
			expected:      `{"contents":null,"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH","includeThoughts":true}}}`,
		},
		{
			name:          "numeric catalog thinking level",
			level:         "XHIGH",
			thinkingLevel: "100",
			include:       true,
			input:         `{"tool_choice":"auto"}`,
			expected:      `{"contents":null,"generationConfig":{"thinkingConfig":{"thinkingLevel":100,"includeThoughts":true}}}`,
		},
		{
			name:     "unmapped effort does not become thinking level",
			level:    "HIGH",
			input:    `{"tool_choice":"auto"}`,
			expected: `{"contents":null}`,
		},
		{
			name:     "catalog thinking budget",
			budget:   2048,
			input:    `{"tool_choice":"required","stop":["a","b"]}`,
			expected: `{"contents":null,"toolConfig":{"functionCallingConfig":{"mode":"ANY"}},"generationConfig":{"stopSequences":["a","b"],"thinkingConfig":{"thinkingBudget":2048,"includeThoughts":false}}}`,
		},
		{
			name:     "flattened function tool choice",
			input:    `{"tool_choice":{"type":"function","name":"lookup"}}`,
			expected: `{"contents":null,"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["lookup"]}}}`,
		},
		{
			name:     "custom tool choice",
			input:    `{"tool_choice":{"type":"custom","name":"apply_patch"}}`,
			expected: `{"contents":null,"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["apply_patch"]}}}`,
		},
		{
			name:     "tool search choice",
			input:    `{"tool_choice":{"type":"tool_search"}}`,
			expected: `{"contents":null,"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["tool_search"]}}}`,
		},
	}
	for _, tc := range tests {
		t.Run(
			tc.name,
			func(t *testing.T) {
				var input openai.ChatRequest
				if err := json.Unmarshal([]byte(tc.input), &input); err != nil {
					t.Fatal(err)
				}

				result, err := antigravity.BuildGenerateContent(
					resolver.ResolvedRequest{
						Model:                "gemini-test",
						OpenAI:               input,
						WireEffort:           tc.level,
						ThinkingLevel:        tc.thinkingLevel,
						ThinkingBudgetTokens: tc.budget,
					},
					tc.include,
				)
				if err != nil {
					t.Fatal(err)
				}

				got, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}

				if string(got) != tc.expected {
					t.Errorf("request = %s, want %s", got, tc.expected)
				}
			},
		)
	}
}

func TestBuildGenerateContentRejectsRemoteImages(t *testing.T) {
	request := resolver.ResolvedRequest{Model: "gemini-test"}
	request.OpenAI.Messages = []openai.ChatMessage{
		{
			Role: "user",
			Content: json.RawMessage(
				`[{"type":"image_url","image_url":{"url":"https://example.com/image"}}]`,
			),
		},
	}
	_, err := antigravity.BuildGenerateContent(request, false)
	var invalid *antigravity.InvalidRequestError
	if !errors.As(err, &invalid) {
		t.Fatalf("error = %v, want InvalidRequestError", err)
	}
}

func TestNewCodeAssistEnvelope(t *testing.T) {
	body := antigravity.GenerateContentRequest{}
	envelope, err := antigravity.NewCodeAssistEnvelope(
		body,
		antigravity.EnvelopeMetadata{
			Model:          "gemini-3-pro",
			Project:        "project-123",
			ConversationID: "conversation-abc",
			SessionID:      "session-abc",
			UnixMillis:     123456789,
			UUID:           "123e4567-e89b-42d3-a456-426614174000",
			Step:           2,
		},
	)
	if err != nil {
		t.Fatalf("NewCodeAssistEnvelope: %v", err)
	}

	encoded, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	const want = `{"model":"gemini-3-pro","project":"project-123","userAgent":"antigravity","requestType":"agent","requestId":"agent/conversation-abc/123456789/123e4567-e89b-42d3-a456-426614174000/2","request":{"contents":null,"sessionId":"session-abc"}}`
	if string(encoded) != want {
		t.Fatalf("envelope = %s, want %s", encoded, want)
	}

	if got := antigravity.ClientUserAgent("2.35.2"); !strings.HasPrefix(
		got,
		"antigravity/hub/2.35.2 (aidev_client; os_type=",
	) {
		t.Fatalf("User-Agent = %q", got)
	}
}

func TestBuildGenerateContentAcceptsNonGeminiModel(t *testing.T) {
	request := resolver.ResolvedRequest{Model: "claude-opus-5-5-high"}
	request.OpenAI.Messages = []openai.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"hello"`)},
	}

	built, err := antigravity.BuildGenerateContent(request, false)
	if err != nil {
		t.Fatalf("BuildGenerateContent: %v", err)
	}

	if len(built.Contents) != 1 {
		t.Fatalf("contents = %+v, want 1 message", built.Contents)
	}
}

func TestBuildGenerateContentRejectsEmptyModel(t *testing.T) {
	for _, model := range []string{"", "   "} {
		_, err := antigravity.BuildGenerateContent(resolver.ResolvedRequest{Model: model}, false)
		var invalid *antigravity.InvalidRequestError
		if !errors.As(err, &invalid) {
			t.Fatalf("model %q error = %v, want InvalidRequestError", model, err)
		}
	}
}

func TestNewCodeAssistEnvelopeAcceptsNonGeminiModel(t *testing.T) {
	envelope, err := antigravity.NewCodeAssistEnvelope(
		antigravity.GenerateContentRequest{},
		antigravity.EnvelopeMetadata{
			Model: "claude-opus-5-5-high",
		},
	)
	if err != nil {
		t.Fatalf("NewCodeAssistEnvelope: %v", err)
	}

	if envelope.Model != "claude-opus-5-5-high" {
		t.Fatalf("envelope.Model = %q, want claude-opus-5-5-high", envelope.Model)
	}
}

func TestNewCodeAssistEnvelopeRejectsEmptyModel(t *testing.T) {
	for _, model := range []string{"", "   "} {
		_, err := antigravity.NewCodeAssistEnvelope(
			antigravity.GenerateContentRequest{},
			antigravity.EnvelopeMetadata{
				Model: model,
			},
		)
		var invalid *antigravity.InvalidRequestError
		if !errors.As(err, &invalid) {
			t.Fatalf("model %q error = %v, want InvalidRequestError", model, err)
		}
	}
}

func TestBuildGenerateContentToolResultImageFallback(t *testing.T) {
	const pngDataURI = "data:image/png;base64,AQ=="
	visionTrue := true
	visionFalse := false

	type wireRequest struct {
		Contents []struct {
			Parts []struct {
				FunctionResponse *struct {
					Response struct {
						Output string `json:"output"`
					} `json:"response"`
				} `json:"functionResponse"`
				InlineData *struct {
					MIMEType string `json:"mimeType"`
					Data     string `json:"data"`
				} `json:"inlineData"`
			} `json:"parts"`
		} `json:"contents"`
	}

	makeRequest := func(vision *bool, toolContent string) resolver.ResolvedRequest {
		var req resolver.ResolvedRequest
		req.Model = "gemini-4-neon-medium"
		req.VisionCapability = vision
		req.OpenAI.Messages = []openai.ChatMessage{
			{Role: "user", Content: json.RawMessage(`"inspect"`)},
			{
				Role: "assistant",
				ToolCalls: []openai.ToolCall{
					{
						ID:   "call_1",
						Type: "function",
						Function: openai.ToolCallFunction{
							Name:      "screenshot",
							Arguments: `{}`,
						},
					},
				},
			},
			{
				Role:       "tool",
				ToolCallID: "call_1",
				Content:    json.RawMessage(toolContent),
			},
		}

		return req
	}

	cases := []struct {
		name        string
		vision      *bool
		toolContent string
		wantOutput  string
	}{
		{
			name:        "vision disabled falls back to placeholder",
			vision:      &visionFalse,
			toolContent: `[{"type":"text","text":"Captured"},{"type":"image_url","image_url":{"url":"` + pngDataURI + `"}}]`,
			wantOutput:  "Captured[image]",
		},
		{
			name:        "unsupported http url falls back to placeholder",
			vision:      &visionTrue,
			toolContent: `[{"type":"text","text":"External"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]`,
			wantOutput:  "External[image]",
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				built, err := antigravity.BuildGenerateContent(
					makeRequest(tc.vision, tc.toolContent),
					false,
				)
				if err != nil {
					t.Fatalf("BuildGenerateContent: %v", err)
				}

				wire, err := json.Marshal(built)
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}

				var decoded wireRequest
				if err := json.Unmarshal(wire, &decoded); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}

				parts := decoded.Contents[2].Parts
				if len(parts) != 1 || parts[0].InlineData != nil ||
					parts[0].FunctionResponse == nil ||
					parts[0].FunctionResponse.Response.Output != tc.wantOutput {
					t.Fatalf("tool parts = %+v, want single fallback %q", parts, tc.wantOutput)
				}
			},
		)
	}
}

func TestBuildGenerateContentDropsTrailingModelTurns(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "trailing reasoning after tool result",
			input:    `{"messages":[{"role":"user","content":"inspect"},{"role":"assistant","tool_calls":[{"type":"function","id":"call_1","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"ok"},{"role":"assistant","reasoning":"interrupted thought"}]}`,
			expected: `{"contents":[{"role":"user","parts":[{"text":"inspect"}]},{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read","args":{}},"thoughtSignature":"skip_thought_signature_validator"}]},{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"read","response":{"output":"ok"}}}]}]}`,
		},
		{
			name:     "trailing assistant text after user",
			input:    `{"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"partial prefix"}]}`,
			expected: `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`,
		},
		{
			name:     "consecutive trailing reasoning and text after tool result",
			input:    `{"messages":[{"role":"user","content":"inspect"},{"role":"assistant","tool_calls":[{"type":"function","id":"call_1","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"ok"},{"role":"assistant","reasoning":"thought"},{"role":"assistant","content":"partial"}]}`,
			expected: `{"contents":[{"role":"user","parts":[{"text":"inspect"}]},{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read","args":{}},"thoughtSignature":"skip_thought_signature_validator"}]},{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"read","response":{"output":"ok"}}}]}]}`,
		},
		{
			name:     "trailing assistant tool call preserved",
			input:    `{"messages":[{"role":"user","content":"inspect"},{"role":"assistant","tool_calls":[{"type":"function","id":"call_1","function":{"name":"read","arguments":"{}"}}]}]}`,
			expected: `{"contents":[{"role":"user","parts":[{"text":"inspect"}]},{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read","args":{}},"thoughtSignature":"skip_thought_signature_validator"}]}]}`,
		},
		{
			name:     "single assistant turn preserved",
			input:    `{"messages":[{"role":"assistant","content":"solo"}]}`,
			expected: `{"contents":[{"role":"model","parts":[{"text":"solo"}]}]}`,
		},
		{
			name:     "multi-turn model-only preserved",
			input:    `{"messages":[{"role":"assistant","reasoning":"thought"},{"role":"assistant","content":"solo"}]}`,
			expected: `{"contents":[{"role":"model","parts":[{"text":"thought"}]},{"role":"model","parts":[{"text":"solo"}]}]}`,
		},
		{
			name:     "trailing text after tool call model turn dropped",
			input:    `{"messages":[{"role":"user","content":"inspect"},{"role":"assistant","tool_calls":[{"type":"function","id":"call_1","function":{"name":"read","arguments":"{}"}}]},{"role":"assistant","content":"partial"}]}`,
			expected: `{"contents":[{"role":"user","parts":[{"text":"inspect"}]},{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read","args":{}},"thoughtSignature":"skip_thought_signature_validator"}]}]}`,
		},
	}

	for _, tc := range tests {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				var input openai.ChatRequest
				if err := json.Unmarshal([]byte(tc.input), &input); err != nil {
					t.Fatal(err)
				}

				built, err := antigravity.BuildGenerateContent(
					resolver.ResolvedRequest{
						Model:  "gemini-4-neon-medium",
						OpenAI: input,
					},
					false,
				)
				if err != nil {
					t.Fatalf("BuildGenerateContent: %v", err)
				}

				wire, err := json.Marshal(built)
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}

				if string(wire) != tc.expected {
					t.Fatalf("got  %s\nwant %s", string(wire), tc.expected)
				}
			},
		)
	}
}
