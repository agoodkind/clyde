package adapter

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

type continuationFixtureRequest struct {
	ID      string                     `json:"requestId"`
	Request continuationFixturePayload `json:"request"`
}

type continuationFixturePayload struct {
	Contents          json.RawMessage `json:"contents"`
	SystemInstruction json.RawMessage `json:"systemInstruction"`
	GenerationConfig  json.RawMessage `json:"generationConfig"`
	SessionID         string          `json:"sessionId"`
	Token             string          `json:"continuationToken"`
}

const checkpointGeneration = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"part "}]}}],"usageMetadata":{"promptTokenCount":7,"cachedContentTokenCount":3,"candidatesTokenCount":2,"thoughtsTokenCount":1,"totalTokenCount":10}}}` + "\n\n"

func TestAntigravityContinuesResponsesWithAccumulatedUsage(t *testing.T) {
	const checkpoint = `data: {"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"YWJj"}],"usageMetadata":{"promptTokenCount":8,"cachedContentTokenCount":4,"candidatesTokenCount":3,"thoughtsTokenCount":2,"totalTokenCount":13}}}` + "\n\n"
	const suffix = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"part "}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":90,"cachedContentTokenCount":70,"candidatesTokenCount":3,"thoughtsTokenCount":1,"totalTokenCount":94}}}` + "\n\n"

	var calls []continuationFixtureRequest
	server := newAntigravityGenerationFixture(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var call continuationFixtureRequest
			if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
				t.Fatal(err)
			}

			calls = append(calls, call)
			if len(calls) == 1 {
				_, _ = io.WriteString(w, checkpointGeneration+checkpoint)

				return
			}

			_, _ = io.WriteString(w, suffix)
		}),
	)
	const input = `"input":"repeat the word twice","instructions":"follow the request","max_output_tokens":12`
	response := requestAntigravityGeneration(t, server, "/v1/responses", input, "openai", true)
	body := response.Body.String()
	if response.Code != http.StatusOK || len(calls) != 2 ||
		strings.Count(body, `"delta":"part "`) != 2 ||
		strings.Count(body, "event: response.completed") != 1 ||
		strings.Contains(body, "event: response.incomplete") ||
		!strings.Contains(body, `"input_tokens":7`) ||
		!strings.Contains(body, `"cached_tokens":3`) ||
		!strings.Contains(body, `"output_tokens":9`) ||
		!strings.Contains(body, `"reasoning_tokens":3`) ||
		!strings.Contains(body, `"total_tokens":16`) {
		t.Fatalf("after %d attempts, got HTTP %d: %s", len(calls), response.Code, body)
	}

	original, resumed := calls[0], calls[1]
	if original.Request.Token != "" || resumed.Request.Token != "YWJj" ||
		original.ID == "" || resumed.ID == "" || original.ID == resumed.ID {
		t.Fatal("continuation did not send the checkpoint with a new request ID")
	}

	resumed.Request.Token = ""
	if !reflect.DeepEqual(original.Request, resumed.Request) {
		t.Fatal("continuation changed input or generation settings")
	}
}

func TestAntigravityContinuationStopsWithoutCheckpointOrBudget(t *testing.T) {
	const finish = `data: {"response":{"candidates":[{"finishReason":"CONTINUATION"}]}}` + "\n\n"
	const checkpoint = `data: {"response":{"candidates":[{"continuationToken":"YWJj"}]}}` + "\n\n"
	const limited = `data: {"response":{"candidates":[{"finishReason":"MAX_TOKENS","continuationToken":"YWJj"}]}}` + "\n\n"

	for _, test := range []struct {
		name      string
		body      string
		maxTokens int
	}{
		{"unusable checkpoint", checkpointGeneration + finish, 12},
		{"output beyond checkpoint", checkpoint + checkpointGeneration + finish, 12},
		{"output allowance exhausted", checkpointGeneration + limited, 3},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				calls := 0
				server := newAntigravityGenerationFixture(
					t,
					http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						calls++
						_, _ = io.WriteString(w, test.body)
					}),
				)

				input := `"input":"tell a short story","max_output_tokens":` + strconv.Itoa(
					test.maxTokens,
				)
				response := requestAntigravityGeneration(
					t,
					server,
					"/v1/responses",
					input,
					"openai",
					true,
				)
				body := response.Body.String()
				if calls != 1 || response.Code != http.StatusOK ||
					!strings.Contains(body, "event: response.incomplete") ||
					!strings.Contains(body, `"reason":"max_output_tokens"`) {
					t.Fatalf("after %d attempts, got HTTP %d: %s", calls, response.Code, body)
				}
			},
		)
	}
}
