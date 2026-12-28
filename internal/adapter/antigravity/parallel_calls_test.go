package antigravity_test

import (
	"encoding/json"
	"testing"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
)

func TestResponsesParallelCallsStayInTheirOriginalTurn(t *testing.T) {
	t.Parallel()

	call := func(id, signature string) openai.ChatMessage {
		t.Helper()
		input := openai.ResponsesInputMessage{
			Type:      "function_call",
			Name:      "read",
			CallID:    id,
			Arguments: json.RawMessage(`{"file":"a"}`),
		}
		message, ok, err := input.ToolMessage()
		if err != nil || !ok {
			t.Fatalf("convert call %s: %v", id, err)
		}

		if signature != "" {
			message.ReplayParts = []render.SyntheticPart{
				{
					Kind:      render.SyntheticToolSignature,
					Origin:    render.OriginAntigravity,
					Ref:       id,
					Signature: signature,
				},
			}
		}

		return message
	}
	output := func(id string) openai.ChatMessage {
		return openai.ChatMessage{Role: "tool", ToolCallID: id, Content: json.RawMessage(`"ok"`)}
	}

	const first, second, third, later = "call_batch_0", "call_batch_1", "call_batch_2", "call_later_0"
	var request resolver.ResolvedRequest
	request.Model = "gemini-fixture"
	request.Responses = new(openai.ResponsesRequest)
	request.OpenAI.Messages = []openai.ChatMessage{
		call(first, "signed-a"),
		call(second, ""),
		output(second),
		call(third, "signed-c"),
		output(first),
		output(third),
		call(later, ""),
		output(later),
	}

	body, err := antigravity.BuildGenerateContent(request, true)
	if err != nil {
		t.Fatal(err)
	}

	if len(body.Contents) != 4 {
		t.Fatalf("got %d content items, want two groups of calls and results", len(body.Contents))
	}

	calls, results := body.Contents[0].Parts, body.Contents[1].Parts
	if len(calls) != 3 || len(results) != 3 {
		t.Fatalf("got %d calls and %d results", len(calls), len(results))
	}

	for index, id := range []string{first, second, third} {
		if calls[index].FunctionCall == nil || calls[index].FunctionCall.ID != id {
			t.Errorf("expected %s at call index %d", id, index)
		}
	}

	for index, id := range []string{second, first, third} {
		if results[index].FunctionResponse == nil || results[index].FunctionResponse.ID != id {
			t.Errorf("expected %s at result index %d", id, index)
		}
	}

	if calls[0].ThoughtSignature != "signed-a" || calls[1].ThoughtSignature != "" ||
		calls[2].ThoughtSignature != "signed-c" {
		t.Error("parallel calls lost or exchanged signatures")
	}

	next := body.Contents[2].Parts
	if len(next) != 1 || next[0].FunctionCall == nil || next[0].FunctionCall.ID != later ||
		next[0].ThoughtSignature != "skip_thought_signature_validator" {
		t.Error("the later turn did not mark its missing first signature")
	}
}

func TestResponsesDoNotCombineCallsAcrossBoundaries(t *testing.T) {
	t.Parallel()

	call := func(id string) openai.ChatMessage {
		return openai.ChatMessage{
			Role: "assistant",
			ToolCalls: []openai.ToolCall{
				{
					ID:       id,
					Function: openai.ToolCallFunction{Name: "read", Arguments: "{}"},
				},
			},
		}
	}
	var request resolver.ResolvedRequest
	request.Model = "gemini-fixture"
	request.Responses = new(openai.ResponsesRequest)
	request.OpenAI.Messages = []openai.ChatMessage{
		call("first"),
		call("second"),
		call("call_alpha_0"),
		call("call_beta_0"),
		{Role: "user", Content: json.RawMessage(`"next"`)},
		call("call_beta_1"),
	}
	body, err := antigravity.BuildGenerateContent(request, true)
	if err != nil {
		t.Fatal(err)
	}

	if len(body.Contents) != len(request.OpenAI.Messages) {
		t.Fatal("unrelated calls shared a content item")
	}
}

func TestResponsesReasoningWithoutReplyKeepsItsOrigin(t *testing.T) {
	t.Parallel()

	var request resolver.ResolvedRequest
	request.Model = "gemini-fixture"

	for _, origin := range []string{"antigravity", "anthropic"} {
		input := openai.ResponsesInputMessage{
			Type:             "reasoning",
			EncryptedContent: "clyde:v1:" + origin + ":opaque",
		}
		message, ok := input.ReasoningMessage()
		if !ok {
			t.Fatal("expected reasoning")
		}

		message.Reasoning = "summary"
		request.OpenAI.Messages = append(
			request.OpenAI.Messages,
			message,
			openai.ChatMessage{Role: "user", Content: json.RawMessage(`"continue"`)},
		)
	}

	body, err := antigravity.BuildGenerateContent(request, true)
	if err != nil {
		t.Fatal(err)
	}

	if len(body.Contents) != 4 {
		t.Fatalf("got %d content items, want 4", len(body.Contents))
	}

	native, foreign := body.Contents[0].Parts, body.Contents[2].Parts
	if len(native) != 2 || native[0].Text == nil || *native[0].Text != "summary" ||
		!native[0].Thought || native[1].ThoughtSignature != "opaque" {
		t.Error("Gemini reasoning must precede the standalone signature")
	}

	if len(foreign) != 1 || foreign[0].Text == nil || *foreign[0].Text != "summary" ||
		foreign[0].Thought || foreign[0].ThoughtSignature != "" {
		t.Error("foreign reasoning must remain plain text")
	}
}
