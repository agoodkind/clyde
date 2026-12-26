package clidriver

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"testing"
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
			case "authenticate":
				writeLine(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{}}`)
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
						`{"jsonrpc":"2.0","id":"perm-mcp","method":"session/request_permission","params":{"sessionId":"sess-1","toolCall":{"toolCallId":"tc-2","title":"clyde-tools:read_file","serverName":"clyde-tools","kind":"other"},"options":[{"optionId":"allow","kind":"allow_once"},{"optionId":"reject","kind":"reject_once"}]}}`,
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

	if err := client.Authenticate(ctx); err != nil {
		t.Fatalf("Authenticate: %v", err)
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
