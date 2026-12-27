package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"testing/synctest"

	"goodkind.io/clyde/internal/adapter/clitransport"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/livetrack"
)

type pipeWorker struct{ done chan struct{} }

func (pipeWorker) Touch()                  {}
func (w pipeWorker) Done() <-chan struct{} { return w.done }
func (w pipeWorker) Close(string) error {
	close(w.done)

	return nil
}

type cliExchange struct {
	method     string
	prompt     string
	checkpoint string
	response   string
	failure    *clitransport.RPCError
	events     []clitransport.RPCEnvelope
}

func cliEvent(method, body string) clitransport.RPCEnvelope {
	return clitransport.RPCEnvelope{Method: method, Params: json.RawMessage(body)}
}

func testAppServer(t *testing.T, script []cliExchange) (*CLIDriver, <-chan bool) {
	t.Helper()
	group := livetrack.NewGroup(livetrack.GroupOptions{})
	driver, err := NewCLIDriver(
		provider.Deps{Auth: rawResponsesNoRefreshAuth{}},
		clitransport.NewSupervisor(group, nil),
		group,
	)
	if err != nil {
		t.Fatal(err)
	}

	input, stdin := io.Pipe()
	stdout, output := io.Pipe()
	w := &cliWorker{
		owner:   driver,
		process: pipeWorker{done: make(chan struct{})},
		account: "configured-account",
	}
	w.rpc = clitransport.NewRPCClient(stdin, stdout, "", cliMaxMessage, w.receive, cliEventRoute)
	pool := clitransport.NewPool[*cliWorker](1)
	driver.Runner = clitransport.NewRunner[*cliWorker, *cliThread](
		pool,
		driver.backend.cfg.CLI.ResolvedTurnTimeout(),
		driver.workerFactory,
	)
	_, release, err := pool.Acquire(
		t.Context(),
		w.account,
		cliPrompt().ConversationKey(),
		func(context.Context) (*cliWorker, error) { return w, nil },
	)
	if err != nil {
		t.Fatal(err)
	}

	release()

	finished := make(chan bool, 1)
	go func() {
		defer close(finished)
		defer input.Close()
		defer output.Close()
		requests := json.NewDecoder(input)
		replies := json.NewEncoder(output)

		for _, step := range script {
			var request clitransport.RPCEnvelope
			if err := requests.Decode(&request); err != nil {
				t.Errorf("read %s: %v", step.method, err)

				return
			}

			if request.Method != step.method {
				t.Errorf("received %s, expected %s", request.Method, step.method)

				return
			}

			if step.prompt != "" {
				var turn turnStartParams
				if json.Unmarshal(request.Params, &turn) != nil || turn.ThreadID != "thread" || len(
					turn.Input,
				) != 1 || turn.Input[0].Text != step.prompt {
					t.Errorf("expected only %q on the existing thread, got %+v", step.prompt, turn)

					return
				}
			}

			if step.method == "thread/inject_items" {
				var history cliHistory
				if json.Unmarshal(request.Params, &history) != nil || len(history.Items) != 3 ||
					(step.checkpoint == "" && history.Items[2].CallID != "call_lookup") ||
					(step.checkpoint != "" && history.Items[1].EncryptedContent != step.checkpoint) {
					t.Error("the new prediction did not receive the caller's complete history")

					return
				}
			}

			if step.response != "" || step.failure != nil {
				reply := clitransport.RPCEnvelope{
					ID:     request.ID,
					Error:  step.failure,
					Result: json.RawMessage(step.response),
				}
				if err := replies.Encode(reply); err != nil {
					t.Error(err)

					return
				}
			}

			if step.method == "turn/start" {
				var response cliTurnResponse
				if err := json.Unmarshal([]byte(step.response), &response); err != nil {
					t.Error(err)

					return
				}

				started := fmt.Sprintf(`{"threadId":"thread","turn":{"id":%q}}`, response.Turn.ID)
				if err := replies.Encode(cliEvent("turn/started", started)); err != nil {
					t.Error(err)

					return
				}
			}

			for _, event := range step.events {
				if err := replies.Encode(event); err != nil {
					t.Error(err)

					return
				}
			}
		}

		finished <- true
	}()

	return driver, finished
}

func cliPrompt() resolver.ResolvedRequest {
	var req resolver.ResolvedRequest
	req.Model = "example"
	req.RequestID = "test-request"
	req.Cursor.ConversationID = "conversation"
	req.OpenAI.Messages = []openai.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"look up the color"`)},
	}
	req.OpenAI.Tools = []openai.Tool{
		{
			Type: "function",
			Function: openai.ToolFunctionSchema{
				Name:       "lookup",
				Parameters: json.RawMessage(`{"type":"object"}`),
			},
		},
	}

	return req
}

const (
	isolatedThread = `{"thread":{"id":"thread"},"model":"example","isolatedDynamicTools":true}`
	startedTurn    = `{"turn":{"id":"turn","status":"inProgress"}}`
	completedTurn  = `{"threadId":"thread","turn":{"id":"turn","status":"completed"}}`
)

func TestCLIStartsFreshWithCallerToolHistory(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			call := cliEvent(
				"item/tool/call",
				`{"threadId":"thread","turnId":"turn","tool":"lookup","arguments":{},"callId":"call_lookup"}`,
			)
			call.ID = json.RawMessage("87")
			script := []cliExchange{
				{
					method:  "thread/start",
					failure: &clitransport.RPCError{Code: -32603, Message: cliPolicyChanged},
				},
				{method: "thread/start", response: isolatedThread},
				{
					method:   "turn/start",
					response: startedTurn,
					events: []clitransport.RPCEnvelope{
						call,
						cliEvent(
							"rawResponseItem/completed",
							`{"threadId":"thread","item":{"type":"function_call","name":"lookup","arguments":"{}","call_id":"call_lookup"}}`,
						),
						cliEvent(
							"rawResponse/completed",
							`{"threadId":"thread","responseId":"first","usage":{"inputTokens":12,"outputTokens":3,"totalTokens":15}}`,
						),
					},
				},
				{method: "turn/interrupt", response: `{"accepted":true}`},
				{method: "thread/unsubscribe", response: `{"status":"unsubscribed"}`},
				{method: "thread/start", response: isolatedThread},
				{
					method:   "thread/inject_items",
					response: `{"accepted":true}`,
					events: []clitransport.RPCEnvelope{
						cliEvent(
							"rawResponseItem/completed",
							`{"threadId":"thread","item":{"type":"function_call","name":"lookup","arguments":"{}","call_id":"call_lookup"}}`,
						),
					},
				},
				{
					method:   "turn/start",
					response: startedTurn,
					events: []clitransport.RPCEnvelope{
						cliEvent(
							"item/reasoning/summaryTextDelta",
							`{"threadId":"thread","itemId":"r","delta":"checking","summaryIndex":0}`,
						),
						cliEvent(
							"item/agentMessage/delta",
							`{"threadId":"thread","delta":"silver"}`,
						),
						cliEvent(
							"rawResponse/completed",
							`{"threadId":"thread","responseId":"second","usage":{"inputTokens":20,"outputTokens":5,"totalTokens":25,"cachedInputTokens":12,"cacheWriteInputTokens":2,"reasoningOutputTokens":4}}`,
						),
						cliEvent(
							"item/agentMessage/delta",
							`{"threadId":"thread","delta":"unexpected second prediction"}`,
						),
						cliEvent("turn/completed", completedTurn),
					},
				},
				{method: "thread/unsubscribe", response: `{"status":"unsubscribed"}`},
			}
			driver, finished := testAppServer(t, script)
			defer driver.Close(t.Context())
			req := cliPrompt()
			var first, second capturingWriter
			result, err := driver.Execute(t.Context(), req, &first)
			if err != nil || result.FinishReason != "tool_calls" ||
				result.Usage.TotalTokens != 15 ||
				len(first.events) != 1 {
				t.Fatalf("tool turn: %+v %v", result, err)
			}

			calls := first.events[0].(render.ToolCallDelta).ToolCalls
			if len(
				calls,
			) != 1 || calls[0].ID != "call_lookup" || calls[0].Function.Name != "lookup" {
				t.Fatalf("tool calls: %+v", calls)
			}

			req.OpenAI.Messages = append(
				req.OpenAI.Messages,
				openai.ChatMessage{Role: "assistant", ToolCalls: calls},
				openai.ChatMessage{
					Role:       "tool",
					ToolCallID: calls[0].ID,
					Content:    json.RawMessage(`"silver"`),
				},
			)
			result, err = driver.Execute(t.Context(), req, &second)
			if closeErr := driver.Close(t.Context()); closeErr != nil {
				t.Fatal(closeErr)
			}

			if err != nil || !<-finished || result.FinishReason != "stop" ||
				result.UpstreamResponseID != "second" ||
				!second.flushed {
				t.Fatalf("result turn: %+v %v", result, err)
			}

			usage := result.Usage
			if usage.TotalTokens != 25 || usage.PromptTokensDetails.CachedTokens != 12 ||
				*usage.PromptTokensDetails.CacheWriteTokens != 2 ||
				usage.CompletionTokensDetails.ReasoningTokens != 4 {
				t.Fatalf("usage: %+v", usage)
			}

			if len(
				second.events,
			) != 3 || second.events[0].(render.ReasoningDelta).Text != "checking" ||
				second.events[1].(render.TextDelta).Text != "silver" ||
				len(first.events) != 1 {
				t.Fatal("stream events used the wrong HTTP response")
			}
		},
	)
}

func TestCLISerialToolCalls(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			first := cliEvent(
				"rawResponseItem/completed",
				`{"threadId":"thread","item":{"type":"function_call","name":"lookup","arguments":"{}","call_id":"one"}}`,
			)
			second := cliEvent(
				"rawResponseItem/completed",
				`{"threadId":"thread","item":{"type":"function_call","name":"lookup","arguments":"{}","call_id":"two"}}`,
			)
			done := cliEvent(
				"rawResponse/completed",
				`{"threadId":"thread","usage":{"inputTokens":5,"outputTokens":8,"totalTokens":13}}`,
			)
			script := []cliExchange{
				{method: "thread/start", response: isolatedThread},
				{
					method:   "turn/start",
					response: startedTurn,
					events:   []clitransport.RPCEnvelope{first, second, done},
				},
				{method: "turn/interrupt", response: `{"accepted":true}`},
				{method: "thread/unsubscribe", response: `{"status":"unsubscribed"}`},
			}
			driver, finished := testAppServer(t, script)
			defer driver.Close(t.Context())
			request := cliPrompt()
			request.OpenAI.ParallelTools = new(false)
			var writer capturingWriter
			result, err := driver.Execute(t.Context(), request, &writer)
			if err != nil || !<-finished || result.Usage.TotalTokens != 13 {
				t.Fatalf("serial prediction: %+v %v", result, err)
			}

			calls := render.CollectMessage(writer.events).ToolCalls
			if len(calls) != 1 || calls[0].ID != "one" {
				t.Fatalf("serial request returned %+v", calls)
			}
		},
	)
}

func TestCLIRefusesUnconfirmedIsolation(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			driver, finished := testAppServer(
				t,
				[]cliExchange{
					{method: "thread/start", response: `{"thread":{"id":"thread"}}`},
					{method: "thread/unsubscribe", response: `{"status":"unsubscribed"}`},
				},
			)
			defer driver.Close(t.Context())
			var writer capturingWriter
			_, err := driver.Execute(t.Context(), cliPrompt(), &writer)
			failure, ok := errors.AsType[*UpstreamStatusError](err)
			if !ok || failure.Status != http.StatusServiceUnavailable || !<-finished ||
				len(writer.events) > 0 {
				t.Fatalf("isolation refusal: %v", err)
			}
		},
	)
}

func TestCLIInterruptsCancelledGeneration(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			driver, finished := testAppServer(
				t,
				[]cliExchange{
					{method: "thread/start", response: isolatedThread},
					{method: "turn/start", response: startedTurn},
					{method: "turn/interrupt", response: `{"accepted":true}`},
					{method: "thread/unsubscribe", response: `{"status":"unsubscribed"}`},
				},
			)
			defer driver.Close(t.Context())
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				_, err := driver.Execute(ctx, cliPrompt(), new(capturingWriter))
				done <- err
			}()
			synctest.Wait()
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) || !<-finished {
				t.Fatalf("canceled turn: %v", err)
			}
		},
	)
}

func TestCLIReusesCompletedThreadWithoutInjectingHistory(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			script := []cliExchange{
				{method: "thread/start", response: isolatedThread},
				{
					method:   "turn/start",
					response: startedTurn,
					prompt:   "look up the color",
					events: []clitransport.RPCEnvelope{
						cliEvent(
							"item/agentMessage/delta",
							`{"threadId":"thread","turnId":"turn","delta":"silver"}`,
						),
						cliEvent(
							"rawResponse/completed",
							`{"threadId":"thread","turnId":"turn","responseId":"one"}`,
						),
						cliEvent("turn/completed", completedTurn),
					},
				},
				{
					method:   "turn/start",
					response: `{"turn":{"id":"next","status":"inProgress"}}`,
					prompt:   "what color?",
					events: []clitransport.RPCEnvelope{
						cliEvent(
							"item/agentMessage/delta",
							`{"threadId":"thread","turnId":"turn","delta":"stale"}`,
						),
						cliEvent(
							"rawResponse/completed",
							`{"threadId":"thread","turnId":"turn","responseId":"stale"}`,
						),
						cliEvent("turn/completed", completedTurn),
						cliEvent(
							"item/agentMessage/delta",
							`{"threadId":"thread","turnId":"next","delta":"silver again"}`,
						),
						cliEvent(
							"rawResponse/completed",
							`{"threadId":"thread","turnId":"next","responseId":"two"}`,
						),
						cliEvent(
							"turn/completed",
							`{"threadId":"thread","turn":{"id":"next","status":"completed"}}`,
						),
					},
				},
				{method: "thread/unsubscribe", response: `{"status":"unsubscribed"}`},
			}
			driver, finished := testAppServer(t, script)
			defer driver.Close(t.Context())
			req := cliPrompt()
			var first, second capturingWriter
			if _, err := driver.Execute(t.Context(), req, &first); err != nil {
				t.Fatal(err)
			}

			req.RequestID = "second"
			req.OpenAI.Messages = append(
				req.OpenAI.Messages,
				openai.ChatMessage{Role: "assistant", Content: json.RawMessage(`"silver"`)},
				openai.ChatMessage{Role: "user", Content: json.RawMessage(`"what color?"`)},
			)
			result, err := driver.Execute(t.Context(), req, &second)
			if err != nil {
				t.Fatal(err)
			}

			if result.UpstreamResponseID != "two" || render.CollectMessage(
				second.events,
			).Text != "silver again" {
				t.Fatalf("unexpected continuation %+v %+v", result, second.events)
			}

			if err := driver.Close(t.Context()); err != nil || !<-finished {
				t.Fatalf("unsubscribe failed: %v", err)
			}
		},
	)
}

func TestCLIRequiresPrivateWorkerStorage(t *testing.T) {
	t.Parallel()
	group := livetrack.NewGroup(livetrack.GroupOptions{})
	sup := clitransport.NewSupervisor(group, nil)

	for _, tc := range []struct {
		cli  config.AdapterCLITransportConfig
		want error
	}{
		{config.AdapterCLITransportConfig{AppDataDir: "persistent"}, errCLIHome},
		{config.AdapterCLITransportConfig{Args: []string{"--log-dir=logs"}}, errCLIStorageOverride},
		{
			config.AdapterCLITransportConfig{Args: []string{"-c", "sqlite_home='shared'"}},
			errCLIStorageOverride,
		},
		{
			config.AdapterCLITransportConfig{Args: []string{"--config=log_dir='persist'"}},
			errCLIStorageOverride,
		},
		{
			config.AdapterCLITransportConfig{
				Args: []string{"-cexperimental_thread_store.endpoint='store'"},
			},
			errCLIStorageOverride,
		},
		{
			config.AdapterCLITransportConfig{
				Args: []string{"-c", "cli_auth_credentials_store='keyring'"},
			},
			errCLIStorageOverride,
		},
		{
			config.AdapterCLITransportConfig{
				Args: []string{
					"--strict-config",
					"-c",
					"model_reasoning_effort='low'",
					"--config=cli_auth_credentials_store='ephemeral'",
				},
			},
			nil,
		},
	} {
		deps := provider.Deps{Auth: rawResponsesNoRefreshAuth{}}
		deps.Config.Codex.CLI = tc.cli
		driver, err := NewCLIDriver(deps, sup, group)
		if !errors.Is(err, tc.want) {
			t.Fatalf("worker config %+v returned %v", tc.cli, err)
		}

		if driver != nil {
			_ = driver.Close(t.Context())
		}
	}
}

func TestCLIReplaysCheckpointDespiteMatchingText(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			start := cliExchange{method: "thread/start", response: isolatedThread}
			stop := cliExchange{method: "thread/unsubscribe", response: `{"status":"unsubscribed"}`}
			turn := cliExchange{
				method:   "turn/start",
				response: startedTurn,
				events: []clitransport.RPCEnvelope{
					cliEvent("item/agentMessage/delta", `{"threadId":"thread","delta":"silver"}`),
					cliEvent("turn/completed", completedTurn),
				},
			}
			driver, finished := testAppServer(
				t,
				[]cliExchange{
					start,
					turn,
					start,
					{
						method:     "thread/inject_items",
						checkpoint: "changed",
						response:   `{"accepted":true}`,
					},
					turn,
					stop,
					stop,
				},
			)
			defer driver.Close(t.Context())
			req := cliPrompt()
			if _, err := driver.Execute(t.Context(), req, new(capturingWriter)); err != nil {
				t.Fatal(err)
			}

			req.OpenAI.Messages = append(
				req.OpenAI.Messages,
				openai.ChatMessage{Role: "assistant", Content: json.RawMessage(`"silver"`)},
				openai.ChatMessage{Role: "user", Content: json.RawMessage(`"again"`)},
			)
			req.OpenAI.Input = json.RawMessage(
				`[
 {"type":"message","role":"user","content":"look up the color"},
 {"type":"compaction","id":"cp","encrypted_content":"changed"},
 {"type":"message","role":"assistant","content":"silver"},
 {"type":"message","role":"user","content":"again"}
 ]`,
			)
			if _, err := driver.Execute(
				t.Context(),
				req,
				new(capturingWriter),
			); err != nil || !<-finished {
				t.Fatalf("checkpoint replay failed: %v", err)
			}
		},
	)
}
