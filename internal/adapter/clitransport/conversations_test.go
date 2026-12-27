package clitransport

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"testing/synctest"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/replay"
	"goodkind.io/clyde/internal/adapter/resolver"
)

type testConversation struct {
	closes int
}

func (session *testConversation) Close(context.Context) {
	session.closes++
}

func chatRequest(key string) resolver.ResolvedRequest {
	var req resolver.ResolvedRequest
	req.Model = "example"
	if key != "" {
		req.OpenAI.Metadata = json.RawMessage(`{"conversation_id":` + strconv.Quote(key) + `}`)
	}

	req.OpenAI.Messages = []openai.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"first"`)},
	}

	return req
}

func nextTurn(req *resolver.ResolvedRequest) {
	req.OpenAI.Messages = append(
		req.OpenAI.Messages,
		openai.ChatMessage{Role: "assistant", Content: json.RawMessage(`"previous answer"`)},
		openai.ChatMessage{Role: "user", Content: json.RawMessage(`"more"`)},
	)
}

type testPrediction struct {
	session   *testConversation
	hold      <-chan bool
	failure   error
	tool      bool
	toolEvent bool
	cancel    context.CancelFunc
}

func (prediction *testPrediction) run(
	_ context.Context,
	prior *testConversation,
	writer provider.EventWriter,
) (*testConversation, provider.Result, error) {
	if prior == nil {
		prior = new(testConversation)
	}

	prediction.session = prior
	if prediction.hold != nil {
		<-prediction.hold
	}

	for _, text := range []string{"previous ", "answer"} {
		if err := writer.WriteEvent(render.TextDelta{Text: text}); err != nil {
			return prior, provider.Result{}, err
		}
	}

	if prediction.cancel != nil {
		prediction.cancel()
	}

	if prediction.toolEvent {
		var event render.ToolCallDelta
		event.ToolCalls = []openai.ToolCall{{ID: "call_1", Type: "function"}}
		if err := writer.WriteEvent(event); err != nil {
			return prior, provider.Result{}, err
		}
	}

	result := provider.Result{FinishReason: "stop"}
	if prediction.tool {
		result.FinishReason = "tool_calls"
		result.ToolCallCount = 1
	}

	return prior, result, prediction.failure
}

func chatPrediction(
	t *testing.T,
	cache *Conversations[*testConversation],
	req resolver.ResolvedRequest,
) *testConversation {
	t.Helper()

	var prediction testPrediction
	if _, err := Predict(t.Context(), cache, req, nil, prediction.run); err != nil {
		t.Fatal(err)
	}

	return prediction.session
}

func TestPredictReusesExactContinuations(t *testing.T) {
	t.Parallel()

	var cache Conversations[*testConversation]
	req := chatRequest("stable")
	first := chatPrediction(t, &cache, req)

	for turn := range 10 {
		nextTurn(&req)
		req.RequestID = strconv.Itoa(turn)
		req.OpenAI.Stream = !req.OpenAI.Stream
		if current := chatPrediction(t, &cache, req); current != first || first.closes != 0 {
			t.Fatalf("lost context on continuation %d", turn)
		}
	}

	cache.Close(t.Context())
	if first.closes != 1 {
		t.Fatalf("closed the shared context %d times", first.closes)
	}
}

func TestPredictReusesPlainTextAcrossWireShapes(t *testing.T) {
	t.Parallel()

	var cache Conversations[*testConversation]
	defer cache.Close(t.Context())
	req := chatRequest("stable")
	original := chatPrediction(t, &cache, req)
	nextTurn(&req)
	req.OpenAI.Messages[1].Content = json.RawMessage(
		`[{"type":"output_text","text":"previous answer","annotations":[]}]`,
	)
	if chatPrediction(t, &cache, req) != original {
		t.Fatal("a Responses text part did not match the streamed answer")
	}

	nextTurn(&req)
	req.OpenAI.Messages[0].Content = json.RawMessage(`[{"type":"input_text","text":"first"}]`)
	req.OpenAI.Messages[1].Content = json.RawMessage(`"previous answer"`)
	req.OpenAI.Messages[2].Content = json.RawMessage(`[{"type":"text","text":"more"}]`)
	req.OpenAI.Messages[3].Content = json.RawMessage(
		`[{"type":"text","text":"previous"},{"type":"text","text":" answer"}]`,
	)
	if chatPrediction(t, &cache, req) != original {
		t.Fatal("equivalent text in earlier turns did not preserve the original conversation")
	}
}

func TestPredictReusesVerifiedTextReplay(t *testing.T) {
	t.Parallel()

	var cache Conversations[*testConversation]
	defer cache.Close(t.Context())
	req := chatRequest("stable")
	original := chatPrediction(t, &cache, req)
	nextTurn(&req)

	const answer = "previous answer"
	record := replay.Record{VisibleDigest: replay.TextFingerprint(answer)}
	parts, ok := record.Parts(answer)
	if !ok || len(parts) != 1 {
		t.Fatal("could not restore the reply text")
	}

	req.OpenAI.Messages[1].ReplayParts = parts
	if chatPrediction(t, &cache, req) != original {
		t.Fatal("verified replay text broke a string continuation")
	}

	nextTurn(&req)
	req.OpenAI.Messages[1].ReplayParts = nil
	req.OpenAI.Messages[3].Content = json.RawMessage(
		`[{"type":"output_text","text":"previous answer"}]`,
	)
	req.OpenAI.Messages[3].ReplayParts = []render.SyntheticPart{
		{Kind: render.SyntheticKindText, Body: "previous "},
		{Kind: render.SyntheticKindText, Body: "answer"},
	}
	if chatPrediction(t, &cache, req) != original {
		t.Fatal("equivalent replay parts broke a continuation with an earlier plain reply")
	}
}

func TestPredictDropsEditedHistory(t *testing.T) {
	t.Parallel()

	changes := map[string]func(*resolver.ResolvedRequest){
		"input": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[0].Content = json.RawMessage(`"edited"`)
		},
		"reply": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[1].Content = json.RawMessage(`"edited"`)
		},
		"changed whitespace": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[1].Content = json.RawMessage(
				`[{"type":"text","text":"previous"},{"type":"text","text":"answer"}]`,
			)
		},
		"image": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[1].Content = json.RawMessage(
				`[{"type":"text","text":"previous answer"},{"type":"image_url","image_url":{"url":"image"}}]`,
			)
		},
		"earlier media": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[0].Content = json.RawMessage(
				`[{"type":"text","text":"first"},{"type":"file","file":{"file_id":"file_1"}}]`,
			)
		},
		"tool call": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[1].ToolCalls = []openai.ToolCall{{ID: "call_1", Type: "function"}}
		},
		"reasoning": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[1].Reasoning = "edited"
		},
		"edited replay text": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[1].ReplayParts = []render.SyntheticPart{
				{Kind: render.SyntheticKindText, Body: "previous "},
			}
		},
		"replayed reasoning": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[1].ReplayParts = []render.SyntheticPart{
				{Kind: render.SyntheticKindText, Body: "previous answer"},
				{Kind: render.SyntheticReasoning, Body: "edited"},
			}
		},
		"signed replay text": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[1].ReplayParts = []render.SyntheticPart{
				{Kind: render.SyntheticKindText, Body: "previous answer", Signature: "extra"},
			}
		},
		"replayed tool data": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[1].ReplayParts = []render.SyntheticPart{
				{Kind: render.SyntheticKindText, Body: "previous answer"},
				{Kind: render.SyntheticToolSignature, Ref: "call_1"},
			}
		},
		"speaker": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[1].Name = "second assistant"
		},
		"annotation": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[1].Content = json.RawMessage(
				`[{"type":"output_text","text":"previous answer","annotations":[{"type":"file_path"}]}]`,
			)
		},
		"earlier metadata": func(req *resolver.ResolvedRequest) {
			req.OpenAI.Messages[0].Content = json.RawMessage(
				`[{"type":"text","text":"first","metadata":{"source":"edited"}}]`,
			)
		},
		"model":        func(req *resolver.ResolvedRequest) { req.Model = "other" },
		"effort":       func(req *resolver.ResolvedRequest) { req.Effort = resolver.EffortHigh },
		"instructions": func(req *resolver.ResolvedRequest) { req.Instructions = "be brief" },
		"tools": func(req *resolver.ResolvedRequest) {
			var tool openai.Tool
			tool.Type = "function"
			tool.Function.Name = "read"
			req.OpenAI.Tools = []openai.Tool{tool}
		},
	}
	for name, edit := range changes {
		t.Run(
			name,
			func(t *testing.T) {
				var cache Conversations[*testConversation]
				defer cache.Close(t.Context())
				req := chatRequest("same")
				first := chatPrediction(t, &cache, req)
				nextTurn(&req)
				edit(&req)
				if current := chatPrediction(
					t,
					&cache,
					req,
				); current == first || first.closes != 1 {
					t.Fatal("reused the original context after an edit")
				}
			},
		)
	}
}

func TestPredictDiscardsUnusableResults(t *testing.T) {
	t.Parallel()

	for _, reason := range []string{"anonymous", "failure", "canceled", "tools", "tool event"} {
		t.Run(
			reason,
			func(t *testing.T) {
				var cache Conversations[*testConversation]
				defer cache.Close(t.Context())
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				req := chatRequest("shared")
				var prediction testPrediction
				switch reason {
				case "anonymous":
					req.OpenAI.Metadata = nil
				case "failure":
					prediction.failure = errors.New("worker stopped")
				case "canceled":
					prediction.cancel = cancel
				case "tools":
					prediction.tool = true
				case "tool event":
					prediction.toolEvent = true
				}

				_, err := Predict(ctx, &cache, req, nil, prediction.run)
				if !errors.Is(err, prediction.failure) {
					t.Fatalf("prediction error = %v, want %v", err, prediction.failure)
				}

				if prediction.session == nil || prediction.session.closes != 1 {
					t.Fatal("did not release the unusable context")
				}

				nextTurn(&req)
				if chatPrediction(t, &cache, req) == prediction.session {
					t.Fatal("reused a retired context")
				}
			},
		)
	}
}

func TestPredictSerializesOnlyTheSameConversation(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			var cache Conversations[*testConversation]
			defer cache.Close(t.Context())

			hold := make(chan bool)
			first := testPrediction{hold: hold}
			start := func(ctx context.Context, req resolver.ResolvedRequest, p *testPrediction) <-chan error {
				done := make(chan error, 1)
				go func() {
					_, err := Predict(ctx, &cache, req, nil, p.run)
					done <- err
				}()
				synctest.Wait()

				return done
			}
			req := chatRequest("first")
			active := start(t.Context(), req, &first)
			nextTurn(&req)
			var waiting, unrelated, canceled testPrediction
			queued := start(t.Context(), req, &waiting)
			ctx, cancel := context.WithCancel(t.Context())
			aborted := start(ctx, req, &canceled)
			cancel()
			other := start(t.Context(), chatRequest("unrelated"), &unrelated)
			if first.session == nil || waiting.session != nil || canceled.session != nil ||
				unrelated.session == nil || unrelated.session == first.session {
				t.Error(
					"different conversations must run independently and matching requests must wait",
				)
			}

			close(hold)
			if err := <-aborted; !errors.Is(err, context.Canceled) {
				t.Errorf("canceled waiter error = %v", err)
			}

			if err := errors.Join(<-active, <-queued, <-other); err != nil {
				t.Fatal(err)
			}

			if waiting.session != first.session {
				t.Fatal("the waiting caller did not reuse the completed context")
			}
		},
	)
}

func TestPredictEvictsLeastRecentlyUsedIdleConversation(t *testing.T) {
	t.Parallel()

	var cache Conversations[*testConversation]

	var sessions [128]*testConversation
	for index := range sessions {
		sessions[index] = chatPrediction(t, &cache, chatRequest(strconv.Itoa(index)))
	}

	req := chatRequest("0")
	nextTurn(&req)
	if chatPrediction(t, &cache, req) != sessions[0] {
		t.Fatal("evicted a conversation before the idle limit")
	}

	newest := chatPrediction(t, &cache, chatRequest("extra"))
	if sessions[0].closes != 0 || sessions[1].closes != 1 || newest.closes != 0 {
		t.Fatal("the 129th conversation must retire the least recently used context")
	}

	cache.Close(t.Context())

	for index, session := range sessions {
		if session.closes != 1 {
			t.Fatalf("conversation %d closed %d times", index, session.closes)
		}
	}
}
