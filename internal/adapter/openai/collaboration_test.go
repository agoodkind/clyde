package openai

import "testing"

func TestCollaborationTarget(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, arguments, recipient, kind string
	}{
		{
			"spawn_agent",
			`{"task_name":"child_2","message":" ask\n","fork_turns":"none"}`,
			"/root/a/child_2",
			"NEW_TASK",
		},
		{"followup_task", `{"target":"b/c","message":" ask\n"}`, "/root/a/b/c", "NEW_TASK"},
		{"followup_task", `{"target":"/root/b","message":" ask\n"}`, "/root/b", "NEW_TASK"},
		{"send_message", `{"target":"b","message":" ask\n"}`, "/root/a/b", "MESSAGE"},
		{"send_message", `{"target":"/root","message":" ask\n"}`, "/root", "MESSAGE"},
		{"send_message", `{"target":"/morpheus","message":" ask\n"}`, "/morpheus", "MESSAGE"},
	} {
		var call ToolCall
		call.Function.Name = ProjectFunctionName("collaboration", test.name)
		call.Function.Arguments = test.arguments
		delivery, ok := CollaborationTarget(call, "/root/a")
		if !ok || delivery.Recipient != test.recipient || string(delivery.Kind) != test.kind ||
			delivery.Payload != " ask\n" {
			t.Fatalf("%s: got %+v %t", test.name, delivery, ok)
		}
	}
}

func TestCollaborationTargetRejectsInvalidCalls(t *testing.T) {
	t.Parallel()

	const valid = `{"task_name":"child","target":"child","message":"ask"}`
	spawn := ProjectFunctionName("collaboration", "spawn_agent")

	send := ProjectFunctionName("collaboration", "send_message")
	for _, test := range []struct {
		author, name, arguments string
	}{
		{"/root", "spawn_agent", valid},
		{"/root", ProjectFunctionName("other", "spawn_agent"), valid},
		{"/root", ProjectFunctionName("collaboration", "list_agents"), valid},
		{"relative", spawn, valid},
		{"/root/Upper", spawn, valid},
		{"/root", spawn, `{"task_name":"/root/a","message":"ask"}`},
		{"/root", spawn, `{"task_name":"a/b","message":"ask"}`},
		{"/root", spawn, `{"task_name":"root","message":"ask"}`},
		{"/root", spawn, `{"target":"a","message":"ask"}`},
		{"/root", send, `{"target":"a","message":" "}`},
		{"/root", send, `{"target":"a/","message":"ask"}`},
		{"/root", send, `{"target":"../b","message":"ask"}`},
		{"/root", send, `{"target":"/root//b","message":"ask"}`},
		{"/root", send, `{"target":"/other","message":"ask"}`},
		{"/root", send, `{"target":123,"message":"ask"}`},
		{"/root", send, `{"message":"ask"}`},
		{"/root", send, `{`},
	} {
		var call ToolCall
		call.Function.Name = test.name
		call.Function.Arguments = test.arguments
		if _, ok := CollaborationTarget(call, test.author); ok {
			t.Fatalf("unexpected delivery for %+v", test)
		}
	}
}
