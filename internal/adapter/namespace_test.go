package adapter

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
)

func TestResponsesNamespaceRoundTrip(t *testing.T) {
	t.Parallel()
	request, err := adapteropenai.UnmarshalResponsesRequest(
		[]byte(
			`{
		"model":"test",
		"input":[
			{"type":"function_call","name":"find","namespace":"orders","call_id":"c","arguments":"{}"},
			{"type":"function_call_output","call_id":"c","output":"found"}
		],
		"tools":[
			{"type":"function","name":"find"},
			{"type":"namespace","name":"orders","description":"Orders","tools":[
				{"type":"function","name":"find","parameters":{"type":"object"}}
			]},
			{"type":"web_search"}
		]
	}`,
		),
	)
	if err != nil {
		t.Fatal(err)
	}

	chat, dropped, failure := responsesRequestToChatRequest(request)
	if failure != nil || strings.Join(dropped, ",") != "web_search" || len(chat.Tools) != 2 {
		t.Fatalf("tool projection: %v, %v, %v", chat.Tools, dropped, failure)
	}

	name := chat.Tools[1].Function.Name
	if name == "find" || len(chat.Messages) != 2 || chat.Messages[1].ToolCallID != "c" ||
		chat.Messages[0].ToolCalls[0].Function.Name != name {
		t.Fatalf("incorrect namespaced replay: %v", chat.Messages)
	}

	echo := adapteropenai.NewResponsesEcho(request)
	var params adapteropenai.ResponsesResponseParams
	params.Echo = &echo
	params.ToolCalls = chat.Messages[0].ToolCalls
	result := adapteropenai.BuildResponsesResponse(params)
	if result.Output[0].Name != "find" || result.Output[0].Namespace != "orders" {
		t.Fatalf("incorrect buffered output: %+v", result.Output)
	}

	recorder := httptest.NewRecorder()
	writer, err := newResponsesStreamWriter(recorder, "resp_test", "test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	writer.echo = &echo
	writer.begin()
	if err := writer.handleToolCalls(params.ToolCalls); err != nil {
		t.Fatal(err)
	}

	var completed adapterprovider.Result
	completed.FinishReason = "tool_calls"
	writer.finish(completed)
	body := recorder.Body.String()
	if strings.Contains(body, name) || strings.Count(body, `"namespace":"orders"`) != 3 {
		t.Fatalf("incorrect streamed call: %s", body)
	}

	if !json.Valid(result.Tools) {
		t.Fatal("missing tool declarations")
	}
}
