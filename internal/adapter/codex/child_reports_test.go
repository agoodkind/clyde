package codex

import (
	"encoding/json"
	"maps"
	"testing"

	"goodkind.io/clyde/internal/adapter/ingresscontract"
	"goodkind.io/clyde/internal/adapter/openai"
)

const (
	firstAgent  = "01941234-0000-7000-8000-000000000001"
	secondAgent = "01941234-0000-7000-8000-000000000002"
)

func notificationText(agent, status string) string {
	return "<subagent_notification>\n" +
		`{"agent_path":"` + agent + `","status":` + status + "}" +
		"\n</subagent_notification>"
}

func notificationInput(t *testing.T, text string) openai.ChatMessage {
	t.Helper()

	content, err := json.Marshal([]openai.ContentPart{{Type: "input_text", Text: text}})
	if err != nil {
		t.Fatal(err)
	}

	return openai.ChatMessage{Role: "user", Content: content}
}

func TestSubagentNotifications(t *testing.T) {
	t.Parallel()

	var history []openai.ChatMessage

	for _, item := range []openai.ResponsesInputMessage{
		{Type: "function_call", CallID: "a", Name: "spawn_agent", Namespace: "multi_agent_v1"},
		{Type: "function_call", CallID: "b", Name: "spawn_agent"},
		{
			Type:   "function_call_output",
			CallID: "b",
			Output: json.RawMessage(
				`"{\"agent_id\":\"` + secondAgent + `\",\"nickname\":\"Ada\"}"`,
			),
		},
		{
			Type:   "function_call_output",
			CallID: "a",
			Output: json.RawMessage(`"{\"agent_id\":\"` + firstAgent + `\"}"`),
		},
	} {
		message, ok, err := item.ToolMessage()
		if !ok || err != nil {
			t.Fatalf("decode %s: %v", item.Type, err)
		}

		history = append(history, message)
	}

	history = append(
		history,
		notificationInput(t, notificationText(secondAgent, `{"errored":"rate limited"}`)),
		notificationInput(t, "Keep going"),
		notificationInput(t, notificationText(firstAgent, `{"completed":"first\nsecond"}`)),
	)

	want := map[int]ingresscontract.AgentNotification{
		4: {
			SourceConversation: ingresscontract.ResponsesThreadKey(secondAgent),
			AgentID:            secondAgent,
			Status:             "errored",
			Message:            "rate limited",
		},
		6: {
			SourceConversation: ingresscontract.ResponsesThreadKey(firstAgent),
			AgentID:            firstAgent,
			Status:             "completed",
			Message:            "first\nsecond",
		},
	}
	if got := subagentNotifications(history); !maps.Equal(got, want) {
		t.Fatalf("reports = %#v, want %#v", got, want)
	}
}

func TestSubagentNotificationsKeepUnmatchedInputAsUserText(t *testing.T) {
	t.Parallel()

	report := notificationText(firstAgent, `{"completed":"done"}`)
	spawn := openai.ChatMessage{
		Role: "assistant",
		ToolCalls: []openai.ToolCall{
			{
				ID:       "spawn",
				Function: openai.ToolCallFunction{Name: "spawn_agent"},
			},
		},
	}
	reply := openai.ChatMessage{
		Role:       "tool",
		ToolCallID: "other",
		Content:    json.RawMessage(`"{\"agent_id\":\"` + firstAgent + `\"}"`),
	}

	mixed, err := json.Marshal([]openai.ContentPart{
		{Type: "input_text", Text: report},
		{Type: "input_image"},
	})
	if err != nil {
		t.Fatal(err)
	}

	history := []openai.ChatMessage{spawn, reply, notificationInput(t, report)}
	reply.ToolCallID = "spawn"
	history = append(
		history,
		reply,
		notificationInput(t, notificationText(secondAgent, `{"errored":"wrong ID"}`)),
		notificationInput(t, "quoted: "+report),
		notificationInput(t, report+" additional request"),
		notificationInput(
			t,
			notificationText(firstAgent, `{"errored":"error","completed":"done"}`),
		),
		notificationInput(t, notificationText(firstAgent, `{"completed":123}`)),
		notificationInput(t, notificationText(firstAgent, `"running"`)),
		openai.ChatMessage{Role: "user", Content: mixed},
	)

	if got := subagentNotifications(history); len(got) != 0 {
		t.Fatalf("unexpected reports: %#v", got)
	}
}
