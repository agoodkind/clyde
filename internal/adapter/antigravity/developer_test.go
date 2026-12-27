package antigravity

import (
	"encoding/json"
	"net/http"
	"testing"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/resolver"
)

func TestMidConversationDeveloperInstructions(t *testing.T) {
	for _, supported := range []bool{false, true} {
		var sent []content
		backend := experimentProvider(
			t,
			func(request *http.Request) (*http.Response, error) {
				if request.URL.Path == availableModelsPath {
					if supported {
						return keepAliveResponse(
							`{"models":{"model":{"supportsMidConversationDeveloperInstructions":true}}}`,
						), nil
					}

					return keepAliveResponse(`{"models":{"model":{}}}`), nil
				}

				var envelope CodeAssistEnvelope
				if err := json.NewDecoder(request.Body).Decode(&envelope); err != nil {
					return nil, err
				}

				sent = envelope.Request.Contents

				return keepAliveResponse(promptReadFrame + generationFinishedFrame), nil
			},
		)

		var req resolver.ResolvedRequest
		req.Model = "model"
		req.OpenAI.Messages = []openai.ChatMessage{
			{Role: "user", Content: json.RawMessage(`"first"`)},
			{Role: "assistant", Content: json.RawMessage(`"answer"`)},
			{Role: "developer", Content: json.RawMessage(`"only after answer"`)},
			{Role: "user", Content: json.RawMessage(`"second"`)},
		}
		_, err := backend.Execute(t.Context(), req, nil)
		if err != nil {
			t.Fatalf("unexpected error (supported=%t): %v", supported, err)
		}

		if len(sent) != 4 || len(sent[2].Parts) != 1 || sent[2].Parts[0].Text == nil {
			t.Fatalf("unexpected instruction order (supported=%t): %+v", supported, sent)
		}

		if !supported {
			const want = "<developer_instructions>\nonly after answer\n</developer_instructions>"
			if sent[2].Role != roleUser || *sent[2].Parts[0].Text != want {
				t.Fatalf(
					"expected tagged user fallback at index 2, got role=%q text=%q",
					sent[2].Role,
					*sent[2].Parts[0].Text,
				)
			}

			continue
		}

		if sent[2].Role != roleDeveloper || *sent[2].Parts[0].Text != "only after answer" {
			t.Fatalf("unexpected instruction order: %+v", sent)
		}
	}
}

func TestMidConversationDeveloperInstructionsWithSystemPromptPrefix(t *testing.T) {
	var sent []content
	backend := experimentProvider(
		t,
		func(request *http.Request) (*http.Response, error) {
			var envelope CodeAssistEnvelope
			if err := json.NewDecoder(request.Body).Decode(&envelope); err != nil {
				return nil, err
			}

			sent = envelope.Request.Contents

			return keepAliveResponse(promptReadFrame + generationFinishedFrame), nil
		},
	)
	backend.systemPromptPrefix = "<identity>\nYou are Antigravity.\n</identity>"

	var req resolver.ResolvedRequest
	req.Model = "model"
	req.OpenAI.Messages = []openai.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"first"`)},
		{Role: "assistant", Content: json.RawMessage(`"answer"`)},
		{Role: "developer", Content: json.RawMessage(`"only after answer"`)},
		{Role: "user", Content: json.RawMessage(`"second"`)},
	}
	if _, err := backend.Execute(t.Context(), req, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(sent) != 4 {
		t.Fatalf("contents len = %d, want 4", len(sent))
	}

	if sent[0].Role != roleUser ||
		*sent[0].Parts[0].Text != "<USER_REQUEST>\nfirst\n</USER_REQUEST>" {
		t.Fatalf("contents[0] = %+v, want wrapped USER_REQUEST", sent[0])
	}

	wantSystem := systemMessageHeader + "only after answer" + systemMessageFooter
	if sent[2].Role != roleUser || *sent[2].Parts[0].Text != wantSystem {
		t.Fatalf(
			"contents[2] = role=%q text=%q, want SYSTEM_MESSAGE",
			sent[2].Role,
			*sent[2].Parts[0].Text,
		)
	}

	if sent[3].Role != roleUser ||
		*sent[3].Parts[0].Text != "<USER_REQUEST>\nsecond\n</USER_REQUEST>" {
		t.Fatalf("contents[3] = %+v, want wrapped USER_REQUEST", sent[3])
	}
}
