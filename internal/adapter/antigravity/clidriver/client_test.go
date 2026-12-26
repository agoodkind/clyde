package clidriver

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"testing/synctest"
)

func TestACPClientPromptStreamsUpdatesAndEnforcesPermissionGuard(t *testing.T) {
	t.Parallel()

	clientIn, serverOut := io.Pipe()
	clientOut, serverIn := io.Pipe()

	client := NewACPClient(serverIn, clientIn)
	defer func() { _ = client.Close() }()

	permissionOutcomes := make(chan acpPermissionResult, 2)

	go func() {
		defer func() { _ = serverOut.Close() }()
		scanner := bufio.NewScanner(clientOut)
		writeLine := func(v string) {
			_, _ = io.WriteString(serverOut, v+"\n")
		}

		for scanner.Scan() {
			var req rpcEnvelope
			if err := json.Unmarshal([]byte(scanner.Text()), &req); err != nil {
				continue
			}

			switch req.Method {
			case "initialize":
				writeLine(
					`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"protocolVersion":1}}`,
				)
			case "session/new":
				writeLine(
					`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"sessionId":"sess-1"}}`,
				)
			case "session/prompt":
				idRaw := string(req.ID)
				go func() {
					writeLine(
						`{"jsonrpc":"2.0","id":"perm-host","method":"session/request_permission","params":{"sessionId":"sess-1","toolCall":{"toolCallId":"tc-1","title":"run_command","kind":"execute"},"options":[{"optionId":"allow","kind":"allow_once"},{"optionId":"reject","kind":"reject_once"}]}}`,
					)
					writeLine(
						`{"jsonrpc":"2.0","id":"perm-mcp","method":"session/request_permission","params":{"sessionId":"sess-1","toolCall":{"toolCallId":"tc-2","name":"call_mcp_tool","title":"MCP Tool read_file","kind":"execute","rawInput":{"ServerName":"clyde-tools","ToolName":"read_file"},"args":{"ServerName":"clyde-tools","ToolName":"read_file"}},"options":[{"optionId":"allow","kind":"allow_once"},{"optionId":"reject","kind":"reject_once"}]}}`,
					)
					writeLine(
						`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking"}}}}`,
					)
					writeLine(
						`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hello"}}}}`,
					)
					writeLine(
						`{"jsonrpc":"2.0","id":` + idRaw + `,"result":{"stopReason":"end_turn","_meta":{"antigravity":{"turnUsage":{"inputTokens":10,"outputTokens":5,"totalTokens":15,"reasoningTokens":2}}}}}`,
					)
				}()
			default:
				if len(req.Result) > 0 {
					var perm acpPermissionResult
					if json.Unmarshal(req.Result, &perm) == nil {
						permissionOutcomes <- perm
					}
				}
			}
		}
	}()

	ctx := t.Context()
	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	session, err := client.NewSession(ctx, "/tmp", nil, "be concise")
	if err != nil || session.SessionID != "sess-1" {
		t.Fatalf("NewSession = %+v %v", session, err)
	}

	var thoughts, text strings.Builder
	result, err := client.Prompt(
		ctx,
		session.SessionID,
		[]acpContentBlock{{Type: acpContentTypeText, Text: "hi", Data: "", MIMEType: ""}},
		func(update acpSessionUpdate) {
			if update.Content == nil {
				return
			}

			switch update.SessionUpdate {
			case acpUpdateAgentThought:
				thoughts.WriteString(update.Content.Text)
			case acpUpdateAgentMessage:
				text.WriteString(update.Content.Text)
			}
		},
	)
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	if thoughts.String() != "thinking" || text.String() != "hello" {
		t.Fatalf(
			"streamed thought=%q text=%q, want thinking/hello",
			thoughts.String(),
			text.String(),
		)
	}

	if result.Meta == nil || result.Meta.Antigravity == nil ||
		result.Meta.Antigravity.TurnUsage == nil ||
		result.Meta.Antigravity.TurnUsage.ReasoningTokens != 2 {
		t.Fatalf("result usage = %+v, want reasoningTokens=2", result.Meta)
	}

	hostPerm := <-permissionOutcomes
	mcpPerm := <-permissionOutcomes
	if hostPerm.Outcome.OptionID != "reject" {
		t.Fatalf("host tool permission = %+v, want reject", hostPerm)
	}

	if mcpPerm.Outcome.OptionID != "allow" {
		t.Fatalf("bridged MCP tool permission = %+v, want allow", mcpPerm)
	}
}

func TestPermissionRequiresConsistentBridgeIdentity(t *testing.T) {
	t.Parallel()
	bridge := &acpMCPRoute{ServerName: acpMCPServerName, ToolName: "read_file"}
	other := &acpMCPRoute{ServerName: "another-server", ToolName: "read_file"}

	for _, test := range []struct {
		call acpPermissionToolCall
		want string
	}{
		{acpPermissionToolCall{ServerName: acpMCPServerName}, "allow"},
		{acpPermissionToolCall{Name: "run_command", RawInput: bridge}, "reject"},
		{acpPermissionToolCall{Name: "call_mcp_tool", RawInput: other}, "reject"},
		{acpPermissionToolCall{Name: "call_mcp_tool", RawInput: bridge, Args: other}, "reject"},
		{
			acpPermissionToolCall{Title: "clyde-tools:read_file", ServerName: other.ServerName},
			"reject",
		},
	} {
		params := acpPermissionRequestParams{
			ToolCall: test.call,
			Options: []acpPermissionOption{
				{Kind: acpPermissionAllowOnce, OptionID: "allow"},
				{Kind: acpPermissionRejectOnce, OptionID: "reject"},
			},
		}

		if got := evaluatePermissionRequest(params).Outcome.OptionID; got != test.want {
			t.Fatalf("permission for %+v = %q, want %q", test.call, got, test.want)
		}
	}
}

func TestPromptDrainsUpdatesBeforeReturning(t *testing.T) {
	t.Parallel()
	synctest.Test(
		t,
		func(t *testing.T) {
			input, stdin := io.Pipe()
			stdout, output := io.Pipe()
			defer input.Close()
			defer output.Close()
			client := NewACPClient(stdin, stdout)
			defer client.Close()

			received := make(chan string)
			finished := make(chan error, 1)
			go func() {
				_, err := client.Prompt(
					t.Context(),
					"first",
					nil,
					func(update acpSessionUpdate) {
						received <- update.Content.Text
					},
				)
				finished <- err
			}()
			reader := json.NewDecoder(input)
			var first rpcEnvelope
			if err := reader.Decode(&first); err != nil {
				t.Fatal(err)
			}

			writer := json.NewEncoder(output)

			for _, text := range []string{"one", "two"} {
				event := rpcEnvelope{
					Method: "session/update",
					Params: json.RawMessage(
						`{"sessionId":"first","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + text + `"}}}`,
					),
				}

				if err := writer.Encode(event); err != nil {
					t.Fatal(err)
				}
			}

			firstReply := rpcEnvelope{
				ID:     first.ID,
				Result: json.RawMessage(`{"stopReason":"end_turn"}`),
			}
			if err := writer.Encode(firstReply); err != nil {
				t.Fatal(err)
			}

			// This session must complete while the first session's writer waits.
			secondDone := make(chan error, 1)
			go func() {
				secondDone <- client.CloseSession(t.Context(), "second")
			}()
			var second rpcEnvelope
			if err := reader.Decode(&second); err != nil {
				t.Fatal(err)
			}

			secondReply := rpcEnvelope{ID: second.ID, Result: json.RawMessage(`{}`)}
			if err := writer.Encode(secondReply); err != nil {
				t.Fatal(err)
			}

			if err := <-secondDone; err != nil {
				t.Fatal(err)
			}

			synctest.Wait()
			select {
			case <-finished:
				t.Fatal("prompt returned before delivering its updates")
			default:
			}

			if <-received != "one" || <-received != "two" {
				t.Fatal("out-of-order updates")
			}

			if err := <-finished; err != nil {
				t.Fatal(err)
			}
		},
	)
}

func TestPromptRejectsMalformedAgentText(t *testing.T) {
	t.Parallel()

	for _, content := range []string{`[]`, `null`, `{"type":"text"}`, `{"type":"text","text":42}`} {
		input, stdin := io.Pipe()
		stdout, output := io.Pipe()
		client := NewACPClient(stdin, stdout)
		go func() {
			defer output.Close()
			defer input.Close()
			var request rpcEnvelope
			if err := json.NewDecoder(input).Decode(&request); err != nil {
				t.Error(err)

				return
			}

			_, _ = io.WriteString(
				output,
				`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"bad","update":{"sessionUpdate":"agent_thought_chunk","content":`+content+`}}}`+"\n",
			)
			reply := rpcEnvelope{
				ID:     request.ID,
				Result: json.RawMessage(`{"stopReason":"end_turn"}`),
			}
			_ = json.NewEncoder(output).Encode(reply)
		}()
		_, err := client.Prompt(t.Context(), "bad", nil, nil)
		_ = client.Close()
		if err == nil || !strings.Contains(err.Error(), "decode agy session update") {
			t.Fatalf("invalid agent content %s returned %v", content, err)
		}
	}
}
