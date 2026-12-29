package adapter

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
)

func TestResponsesCollaborationPlaintextArguments(t *testing.T) {
	t.Parallel()

	request, err := openai.UnmarshalResponsesRequest(
		[]byte(
			`{
		"model":"test",
		"tools":[
			{"type":"namespace","name":"collaboration","tools":[
				{"type":"function","name":"spawn_agent"},
				{"type":"function","name":"send_message"},
				{"type":"function","name":"followup_task"},
				{"type":"function","name":"list_agents"}
			]},
			{"type":"namespace","name":"other","tools":[{"type":"function","name":"send_message"}]},
			{"type":"function","name":"spawn_agent"}
		]
	}`,
		),
	)
	if err != nil {
		t.Fatal(err)
	}

	echo := openai.NewResponsesEcho(request)

	for _, tc := range []struct {
		namespace string
		name      string
		plaintext bool
	}{
		{"collaboration", "spawn_agent", true},
		{"collaboration", "send_message", true},
		{"collaboration", "followup_task", true},
		{"collaboration", "list_agents", false},
		{"other", "send_message", false},
		{"", "spawn_agent", false},
	} {
		t.Run(
			tc.namespace+"/"+tc.name,
			func(t *testing.T) {
				var call openai.ToolCall
				call.Type = "function"
				call.Function.Name = openai.ProjectFunctionName(tc.namespace, tc.name)
				call.Function.Arguments = `{"message":"hello"}`

				var params openai.ResponsesResponseParams
				params.Echo = &echo
				params.ToolCalls = []openai.ToolCall{call}
				response := openai.BuildResponsesResponse(params)
				body, err := json.Marshal(response.Output[0])
				if err != nil {
					t.Fatal(err)
				}

				checkPlaintextArguments(t, body, tc.plaintext)

				recorder := httptest.NewRecorder()
				writer, err := newResponsesStreamWriter(recorder, "resp_test", "test", nil, nil)
				if err != nil {
					t.Fatal(err)
				}

				writer.echo = &echo
				if err := writer.begin(); err != nil {
					t.Fatal(err)
				}

				if err := writer.handleToolCalls(params.ToolCalls); err != nil {
					t.Fatal(err)
				}

				var completed provider.Result
				completed.FinishReason = "tool_calls"
				if err := writer.finish(completed); err != nil {
					t.Fatal(err)
				}

				checkStreamedArguments(t, recorder.Body.Bytes(), tc.plaintext)
			},
		)
	}
}

func checkStreamedArguments(t *testing.T, body []byte, plaintext bool) {
	t.Helper()

	names, frames := responsesStreamEvents(t, body)
	frame := func(name string) map[string]json.RawMessage {
		t.Helper()

		index := indexOfEvent(names, name)
		if index < 0 {
			t.Fatalf("missing %s event", name)
		}

		return frames[index]
	}
	checkPlaintextArguments(t, frame("response.output_item.added")["item"], plaintext)
	checkPlaintextArguments(t, frame("response.output_item.done")["item"], plaintext)

	var result struct {
		Output []json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(frame("response.completed")["response"], &result); err != nil {
		t.Fatal(err)
	}

	checkPlaintextArguments(t, result.Output[0], plaintext)
}

func checkPlaintextArguments(t *testing.T, body []byte, plaintext bool) {
	t.Helper()

	want := ""
	if plaintext {
		want = "[]"
	}

	got := decodeJSONObject(t, body)["encrypted_function_args"]
	if string(got) != want {
		t.Errorf("encrypted_function_args = %q, want %q", got, want)
	}
}
