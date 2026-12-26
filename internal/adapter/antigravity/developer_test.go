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
		if !supported {
			if err == nil || sent != nil {
				t.Fatal("sent an instruction to an unsupported model")
			}

			continue
		}

		if err != nil || len(sent) != 4 || sent[2].Role != roleDeveloper ||
			len(sent[2].Parts) != 1 || *sent[2].Parts[0].Text != "only after answer" {
			t.Fatalf("unexpected instruction order: %+v, err %v", sent, err)
		}
	}
}
