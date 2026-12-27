package clidriver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/resolver"
)

type recordedPrompt struct {
	session acpSessionNewParams
	turn    acpSessionPromptParams
	closed  []string
}

func recordPrompts(
	t *testing.T,
	prompts chan<- recordedPrompt,
	cancelled chan<- string,
	firstStop string,
) *ACPClient {
	t.Helper()
	input, stdin := io.Pipe()
	stdout, output := io.Pipe()
	go func() {
		defer output.Close()
		defer input.Close()
		sessionCount := 0
		var current acpSessionNewParams
		var closed []string

		scanner := bufio.NewScanner(input)
		for scanner.Scan() {
			var envelope rpcEnvelope
			if err := json.Unmarshal(scanner.Bytes(), &envelope); err != nil {
				t.Error(err)

				return
			}

			result := "{}"
			switch envelope.Method {
			case "initialize":
				result = `{"protocolVersion":1}`
			case "session/set_config_option":
			case "session/cancel":
				var request acpSessionCloseParams
				if err := json.Unmarshal(envelope.Params, &request); err != nil {
					t.Error(err)

					return
				}

				if cancelled == nil {
					t.Error("unexpected cancellation after completion")

					return
				}

				cancelled <- request.SessionID

				continue
			case "session/close":
				var params acpSessionCloseParams
				if err := json.Unmarshal(envelope.Params, &params); err != nil {
					t.Error(err)

					return
				}

				closed = append(closed, params.SessionID)
			case "session/new":
				sessionCount++
				current = acpSessionNewParams{}
				if err := json.Unmarshal(envelope.Params, &current); err != nil {
					t.Error(err)

					return
				}

				result = fmt.Sprintf(`{"sessionId":"session-%d"}`, sessionCount)
			case "session/prompt":
				var params acpSessionPromptParams
				if err := json.Unmarshal(envelope.Params, &params); err != nil {
					t.Error(err)

					return
				}

				prompts <- recordedPrompt{session: current, turn: params, closed: closed}
				if len(current.MCPServers) > 0 && len(params.Prompt) == 1 {
					for _, kind := range []string{"tool_call", "tool_call_update"} {
						_, err := fmt.Fprintf(
							output,
							`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":%q,"content":[{"type":"text","text":"metadata"}],"usage":{"totalTokens":12}}}}`+"\n",
							params.SessionID,
							kind,
						)
						if err != nil {
							return
						}
					}

					go requestRead(t, current.MCPServers[0])

					continue
				}

				if _, err := fmt.Fprintf(
					output,
					`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"actual"}}}}`+"\n",
					params.SessionID,
				); err != nil {
					return
				}

				result = `{"stopReason":"` + firstStop + `","usage":{"totalTokens":16}}`
				firstStop = "end_turn"
			default:
				t.Errorf("unexpected RPC %s", envelope.Method)

				return
			}

			if _, err := fmt.Fprintf(
				output,
				`{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n",
				envelope.ID,
				result,
			); err != nil {
				return
			}
		}
	}()

	return NewACPClient(stdin, stdout)
}

func requestRead(t *testing.T, server acpMCPServer) {
	t.Helper()
	request, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		server.URL,
		strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_file","arguments":{"path":"notes.txt"}}}`,
		),
	)
	if err != nil {
		t.Error(err)

		return
	}

	for _, header := range server.Headers {
		request.Header.Set(header.Name, header.Value)
	}

	// The server closes the connection after the driver emits the tool call.
	if response, err := http.DefaultClient.Do(request); err == nil {
		response.Body.Close()
	}
}

func TestDriverReusesOnlyMatchingConversationHistory(t *testing.T) {
	t.Parallel()

	t.Run("matching", func(t *testing.T) { checkContinuation(t, "actual", "end_turn") })
	t.Run("edited", func(t *testing.T) { checkContinuation(t, "answer", "end_turn") })
	t.Run(
		"cancelled after text",
		func(t *testing.T) { checkContinuation(t, "actual", "cancelled") },
	)
}

func checkContinuation(t *testing.T, reply, firstStop string) {
	t.Helper()
	t.Parallel()
	prompts := make(chan recordedPrompt, 2)
	driver, err := NewDriver(DriverDeps{
		SpawnClient: func(context.Context) (*ACPClient, error) {
			return recordPrompts(t, prompts, nil, firstStop), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer driver.Close(t.Context())
	var req resolver.ResolvedRequest
	req.Cursor.ConversationID = "stable-chat"
	req.Cursor.WorkspacePath = "/first"
	req.Instructions = "initial"
	req.OpenAI.Messages = []adapteropenai.ChatMessage{
		{Role: "user", Content: json.RawMessage(`"first"`)},
	}
	writer := &sliceEventWriter{}
	result, err := driver.Execute(t.Context(), req, writer)
	if firstStop == "cancelled" {
		if len(writer.events) == 0 {
			t.Fatal("expected partial output before cancellation")
		}

		if err == nil || result.FinishReason == "stop" {
			t.Errorf("cancelled turn returned finish %q, error %v", result.FinishReason, err)
		}
	} else if err != nil {
		t.Fatal(err)
	}

	first := <-prompts
	req.OpenAI.Messages = append(
		req.OpenAI.Messages,
		adapteropenai.ChatMessage{
			Role:    "assistant",
			Content: json.RawMessage(fmt.Sprintf("%q", reply)),
		},
		adapteropenai.ChatMessage{Role: "user", Content: json.RawMessage(`"second"`)},
	)
	if _, err := driver.Execute(t.Context(), req, nil); err != nil {
		t.Fatal(err)
	}

	second := <-prompts
	if firstStop == "end_turn" && reply == "actual" {
		if second.turn.SessionID != first.turn.SessionID || len(second.closed) != 0 ||
			len(second.turn.Prompt) != 1 ||
			second.turn.Prompt[0].Text != "second" {
			t.Fatalf("expected only the new input on the original session: %+v", second)
		}

		return
	}

	if first.turn.SessionID == second.turn.SessionID || len(second.closed) != 1 ||
		second.closed[0] != first.turn.SessionID {
		t.Fatalf("expected a fresh session after closing %s, got %+v", first.turn.SessionID, second)
	}

	if second.session.CWD != "/first" ||
		second.session.Meta.Antigravity.SystemPrompt.Append != "initial" {
		t.Fatalf("missing request options %+v", second.session)
	}

	blocks := second.turn.Prompt
	if len(blocks) != 3 || blocks[0].Text != "User: first" ||
		blocks[1].Text != "Assistant: "+reply ||
		blocks[2].Text != "User: second" {
		t.Fatalf("second request history %+v", blocks)
	}
}
