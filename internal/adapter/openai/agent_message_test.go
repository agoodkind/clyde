package openai

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAgentMessagePreservesAttribution(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"NEW_TASK", "MESSAGE", "FINAL_ANSWER"} {
		header := "Message Type: " + kind + "\nTask name: /root/child\nSender: /root\nPayload:\n"
		raw := `{"type":"agent_message","author":"/root","recipient":"/root/child","content":[` +
			`{"type":"input_text","text":"Message Type: ` + kind +
			`\nTask name: /root/child\nSender: /root\nPayload:\n"},` +
			`{"type":"input_text","text":"Read "},{"type":"input_text","text":"the report.\n"}]}`
		var item ResponsesInputMessage
		if err := json.Unmarshal([]byte(raw), &item); err != nil {
			t.Fatal(err)
		}

		message, handled, err := item.AgentMessage()
		if err != nil || !handled || message.Role != "user" {
			t.Fatalf("%s: role=%q handled=%v err=%v", kind, message.Role, handled, err)
		}

		if text, ok := message.PlainContentText(); !ok || text != header+"Read the report.\n" {
			t.Fatalf("%s: unexpected message %q", kind, text)
		}

		want := AgentDelivery{
			Author:    "/root",
			Recipient: "/root/child",
			Kind:      DeliveryKind(kind),
			Payload:   "Read the report.\n",
			Timestamp: "",
		}
		if message.Agent == nil || *message.Agent != want {
			t.Fatalf("%s: unexpected delivery %+v", kind, message.Agent)
		}
	}
}

func TestAgentMessageAttributesBareText(t *testing.T) {
	t.Parallel()

	var item ResponsesInputMessage
	item.Type = "agent_message"
	item.Role = "system"
	item.Author = "/root/child"
	item.Recipient = "/root"
	item.Timestamp = json.RawMessage(`"2026-12-28T19:49:27.634-08:00"`)
	item.Content = json.RawMessage(`[{"type":"input_text","text":"Task complete."}]`)
	message, handled, err := item.AgentMessage()
	if err != nil || !handled || message.Role != "user" {
		t.Fatalf("role=%q handled=%v err=%v", message.Role, handled, err)
	}

	const want = "Message Type: MESSAGE\nTask name: /root\nSender: /root/child\nPayload:\nTask complete."
	if text, ok := message.PlainContentText(); !ok || text != want {
		t.Fatalf("unexpected message %q", text)
	}

	if message.Agent == nil || message.Agent.Kind != "MESSAGE" ||
		message.Agent.Timestamp != "2026-12-29T03:49:27.634Z" || message.Agent.Payload != "Task complete." {
		t.Fatalf("unexpected delivery %+v", message.Agent)
	}

	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}

	var decoded ChatMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}

	if decoded.Agent != nil || strings.Count(string(raw), "Task complete.") != 1 {
		t.Fatalf("agent metadata leaked into the chat request: %s", raw)
	}

	item.Timestamp = json.RawMessage(`"sensitive"`)
	if _, _, err := item.AgentMessage(); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("expected a sanitized timestamp error, got %v", err)
	}
}

func TestAgentMessageRejectsIncompleteDelivery(t *testing.T) {
	t.Parallel()

	const header = `{"type":"input_text","text":"Message Type: NEW_TASK\nTask name: /root/child\nSender: /root\nPayload:\n"}`
	const text = `[{"type":"input_text","text":"sensitive"}]`
	for _, test := range []struct {
		author, recipient, parts, reason string
	}{
		{"", "/root", text, "author"},
		{"/root", "", text, "recipient"},
		{"/root", "/root\nsensitive", text, "recipient"},
		{"/root", "/root/child", `null`, "input_text"},
		{"/root", "/root/child", `[]`, "input_text"},
		{"/root", "/root/child", `[{"type":"input_text"}]`, "content[0]"},
		{"/root", "/root/child", `[` + header + `]`, "input_text"},
		{"/root", "/root/other", `[` + header + `]`, "sender"},
		{
			"/root",
			"/root/child",
			`[` + header + `,{"type":"unknown","text":"sensitive"}]`,
			"content[1]",
		},
		{
			"/root",
			"/root/child",
			`[` + header + `,{"type":"encrypted_content","encrypted_content":"sensitive"}]`,
			"encrypted",
		},
	} {
		var item ResponsesInputMessage
		item.Type = "agent_message"
		item.Author = test.author
		item.Recipient = test.recipient
		item.Content = json.RawMessage(test.parts)
		message, handled, err := item.AgentMessage()
		if !handled || err == nil || !strings.Contains(err.Error(), test.reason) ||
			strings.Contains(err.Error(), "sensitive") || len(message.Content) != 0 {
			t.Fatalf("expected rejection for %s, got handled=%v err=%v", test.reason, handled, err)
		}
	}
}
