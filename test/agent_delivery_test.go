package test

import (
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/openai"
)

func TestGeminiAgentDelivery(t *testing.T) {
	const tools = `,"tools":[{"type":"namespace","name":"collaboration","tools":[
		{"type":"function","name":"spawn_agent","parameters":{"type":"object"}},
		{"type":"function","name":"followup_task","parameters":{"type":"object"}}
	]}]`
	const prompt = `[
		{"role":"user","content":"Choose a test."},
		{"role":"assistant","content":"Check the sum."},
		{"role":"user","content":"Delegate the check."}
	]`
	const task = `[{"type":"agent_message","author":"/root","recipient":"/root/check",
		"timestamp":"2026-12-28T19:49:27.634-08:00","content":[{"type":"input_text",
		"text":"Message Type: NEW_TASK\nTask name: /root/check\nSender: /root\nPayload:\nCheck  the sum.\nKeep both terms."}]}]`
	const reply = `[{"type":"agent_message","author":"/root/check","recipient":"/root",
		"content":[{"type":"input_text",
		"text":"Message Type: FINAL_ANSWER\nTask name: /root\nSender: /root/check\nPayload:\nok"}]}]`
	const retry = `[{"type":"agent_message","author":"/root","recipient":"/root/check",
		"content":[{"type":"input_text",
		"text":"Message Type: NEW_TASK\nTask name: /root/check\nSender: /root\nPayload:\nCheck again."}]}]`
	const ok = `{"text":"ok"}`

	spawn := `{"functionCall":{"id":"start","name":"` + openai.ProjectFunctionName(
		"collaboration",
		"spawn_agent",
	) +
		`","args":{"task_name":"check","message":"Check  the sum.\nKeep both terms."}},"thoughtSignature":"signed-start"}`
	followup := `{"functionCall":{"id":"retry","name":"` + openai.ProjectFunctionName(
		"collaboration",
		"followup_task",
	) +
		`","args":{"target":"/root/check","message":"Check again."}},"thoughtSignature":"signed-retry"}`

	for index, name := range []string{"OpenAI", "Cursor"} {
		t.Run(
			name,
			func(t *testing.T) {
				requests := make(chan antigravity.CodeAssistRequest, 1)
				replies := make(chan string, 1)
				client := agentClient{
					listener: scriptedAgentAdapter(t, requests, replies)[index],
					requests: requests,
					tools:    tools,
				}

				// Codex starts the child before it sends the parent tool result.
				replies <- spawn
				parent := client.send(t, "root", "", prompt)
				replies <- ok
				child := client.send(t, "worker", "root", task)
				checkAgentDelivery(
					t,
					child,
					parent.Labels,
					"timestamp=2026-12-29T03:49:27.634Z ",
					"Check  the sum.\nKeep both terms.",
				)

				replies <- followup
				report := client.send(t, "root", "", reply)
				checkAgentDelivery(t, report, child.Labels, "", "ok")

				replies <- ok
				next := client.send(t, "worker", "root", retry)
				checkAgentDelivery(t, next, report.Labels, "", "Check again.")

				const failure = "Agent errored: exceeded retry limit"
				replies <- ok
				unmatched := client.send(
					t,
					"root",
					"",
					strings.Replace(reply, "Payload:\\nok", "Payload:\\n"+failure, 1),
				)
				if unmatched.Labels.InboundEdges != "" {
					t.Errorf(
						"unmatched failure refers to a generated reply: %q",
						unmatched.Labels.InboundEdges,
					)
				}
				if !strings.Contains(agentText(t, unmatched), failure) {
					t.Error("Gemini did not receive the failure")
				}
			},
		)
	}
}

func checkAgentDelivery(
	t *testing.T,
	request antigravity.CodeAssistRequest,
	sender *antigravity.CodeAssistLabels,
	timestamp string,
	payload string,
) {
	t.Helper()
	message := agentText(t, request)
	want := "<SYSTEM_MESSAGE>\n[Message] " + timestamp + "sender=" + sender.CascadeID +
		" priority=MESSAGE_PRIORITY_HIGH content=" + payload + "\n</SYSTEM_MESSAGE>"
	if !strings.HasSuffix(message, want) || strings.Contains(message, "<USER_REQUEST>") {
		t.Errorf("Gemini received %q, want a system message ending in %q", message, want)
	}

	edge := "0=" + sender.CascadeID + "@" + sender.LastStepIndex + "|" + sender.RootCascadeID
	if request.Labels.InboundEdges != edge {
		t.Errorf("inbound edges = %q, want %q", request.Labels.InboundEdges, edge)
	}
}

func agentText(t *testing.T, request antigravity.CodeAssistRequest) string {
	t.Helper()
	if len(request.Contents) != 1 || len(request.Contents[0].Parts) != 1 ||
		request.Contents[0].Parts[0].Text == nil {
		t.Fatal("expected a single agent message")
	}

	return *request.Contents[0].Parts[0].Text
}

func TestRepeatedAgentCallsDoNotInventSourceSteps(t *testing.T) {
	const tools = `,"tools":[{"type":"namespace","name":"collaboration","tools":[
		{"type":"function","name":"send_message","parameters":{"type":"object"}}
	]}]`
	const task = `[{"type":"agent_message","author":"/root","recipient":"/root/check",
		"content":[{"type":"input_text","text":"Message Type: NEW_TASK\nTask name: /root/check\nSender: /root\nPayload:\nFirst task."}]},
		{"type":"agent_message","author":"/root","recipient":"/root/check",
		"content":[{"type":"input_text","text":"Check again."}]}]`
	const prompt = `[{"role":"user","content":"Check the result."}]`
	const ok = `{"text":"ok"}`
	send := `{"functionCall":{"id":"first","name":"` + openai.ProjectFunctionName(
		"collaboration",
		"send_message",
	) +
		`","args":{"target":"check","message":"Check again."}},"thoughtSignature":"signed"}`
	requests := make(chan antigravity.CodeAssistRequest, 1)
	replies := make(chan string, 1)
	client := agentClient{
		listener: scriptedAgentAdapter(t, requests, replies)[0],
		requests: requests,
		tools:    tools,
	}

	replies <- send
	parent := client.send(t, "root", "", prompt)
	replies <- ok
	child := client.send(t, "worker", "root", task)
	want := "1=" + parent.Labels.CascadeID + "@" + parent.Labels.LastStepIndex + "|" + parent.Labels.RootCascadeID
	if child.Labels.InboundEdges != want {
		t.Fatalf("ordinary message edge = %q, want %q", child.Labels.InboundEdges, want)
	}

	replies <- strings.Replace(send, "first", "second", 1)
	client.send(t, "root", "", prompt)
	replies <- ok
	repeated := client.send(t, "worker", "root", task)
	if repeated.Labels.InboundEdges != "" {
		t.Fatalf("ambiguous delivery has a source: %s", repeated.Labels.InboundEdges)
	}
}
