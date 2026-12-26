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
	"testing/synctest"

	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/resolver"
)

type recordedPrompt struct {
	session acpSessionNewParams
	turn    acpSessionPromptParams
	closed  []string
}

func recordPrompts(t *testing.T, prompts chan<- recordedPrompt) *ACPClient {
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
			case "authenticate", "session/set_config_option":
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
				result = `{"stopReason":"end_turn"}`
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

func TestDriverRefreshesSessionInputs(t *testing.T) {
	prompts := make(chan recordedPrompt, 10)
	driver, err := NewDriver(DriverDeps{
		SpawnClient: func(context.Context) (*ACPClient, error) {
			return recordPrompts(t, prompts), nil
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
	run := func(id int, wantBlocks int) recordedPrompt {
		t.Helper()
		if _, err := driver.Execute(t.Context(), req, nil); err != nil {
			t.Fatal(err)
		}

		p := <-prompts
		if p.turn.SessionID != fmt.Sprintf("session-%d", id) || len(p.turn.Prompt) != wantBlocks ||
			len(p.closed) != id-1 ||
			len(prompts) != 0 {
			t.Fatalf(
				"expected session %d with %d blocks, got %s with %d blocks and %d closed sessions",
				id,
				wantBlocks,
				p.turn.SessionID,
				len(p.turn.Prompt),
				len(p.closed),
			)
		}

		if wantBlocks == 3 &&
			(p.turn.Prompt[0].Text != "User: first" || p.turn.Prompt[1].Text != "Assistant: answer" || p.turn.Prompt[2].Text != "User: second") {
			t.Fatalf("history replay = %+v", p.turn.Prompt)
		}

		return p
	}
	run(1, 1)
	req.OpenAI.Messages = append(
		req.OpenAI.Messages,
		adapteropenai.ChatMessage{Role: "assistant", Content: json.RawMessage(`"answer"`)},
		adapteropenai.ChatMessage{Role: "user", Content: json.RawMessage(`"second"`)},
	)
	req.Model = "another-model"
	run(1, 1)
	req.Instructions = "updated"
	if p := run(2, 3); p.session.Meta.Antigravity.SystemPrompt.Append != "updated" {
		t.Fatal("missing updated system instructions")
	}

	req.Cursor.WorkspacePath = "/second"
	if p := run(3, 3); p.session.CWD != "/second" {
		t.Fatal("missing new workspace")
	}

	req.OpenAI.Tools = []adapteropenai.Tool{
		{
			Type:     "function",
			Function: adapteropenai.ToolFunctionSchema{Name: "read", Description: "old"},
		},
	}
	firstTool := run(4, 3)
	if len(firstTool.session.MCPServers) != 1 {
		t.Fatal("missing initial bridge")
	}

	req.OpenAI.Tools[0].Function.Description = "updated"
	secondTool := run(5, 3)
	if len(secondTool.session.MCPServers) != 1 {
		t.Fatal("missing replacement bridge")
	}

	checkToolDescription(t, secondTool.session.MCPServers[0], "updated")
	req.OpenAI.Tools = nil
	if p := run(6, 3); len(p.session.MCPServers) != 0 {
		t.Fatal("removed tools still registered")
	}
}

func TestDriverKeepsActiveSessionUntilPromptCompletes(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			prompts := make(chan recordedPrompt)
			driver, err := NewDriver(DriverDeps{
				SpawnClient: func(context.Context) (*ACPClient, error) {
					return recordPrompts(t, prompts), nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer driver.Close(t.Context())

			var first resolver.ResolvedRequest
			first.Cursor.ConversationID = "concurrent-chat"
			first.Instructions = "initial"
			first.OpenAI.Messages = []adapteropenai.ChatMessage{
				{Role: "user", Content: json.RawMessage(`"first"`)},
			}
			updated := first
			updated.Instructions = "updated"
			results := make(chan error, 2)
			execute := func(request resolver.ResolvedRequest) {
				_, executeErr := driver.Execute(t.Context(), request, nil)
				results <- executeErr
			}

			go execute(first)
			synctest.Wait()
			go execute(updated)
			synctest.Wait()

			driver.mu.Lock()
			active := driver.sessions[first.Cursor.ConversationID]
			driver.mu.Unlock()

			originalPrompt := <-prompts
			replacementPrompt := <-prompts

			for range 2 {
				if executeErr := <-results; executeErr != nil {
					t.Error(executeErr)
				}
			}

			if active == nil || active.sessionID != originalPrompt.turn.SessionID {
				t.Fatal(
					"the concurrent request retired a session before the active prompt completed",
				)
			}

			if replacementPrompt.turn.SessionID == originalPrompt.turn.SessionID ||
				replacementPrompt.session.Meta.Antigravity.SystemPrompt.Append != "updated" {
				t.Fatal("the second request did not open a session with its own instructions")
			}
		},
	)
}

func checkToolDescription(t *testing.T, server acpMCPServer, want string) {
	t.Helper()
	req, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		server.URL,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`),
	)
	if err != nil {
		t.Fatal(err)
	}

	for _, header := range server.Headers {
		req.Header.Set(header.Name, header.Value)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var reply struct {
		Result struct {
			Tools []struct {
				Description string `json:"description"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		t.Fatal(err)
	}

	if len(reply.Result.Tools) != 1 || reply.Result.Tools[0].Description != want {
		t.Fatalf("wrong tool list: %+v", reply)
	}
}
