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

func TestResponsesToolSearchAndCustomRoundTrip(t *testing.T) {
	t.Parallel()

	request, err := adapteropenai.UnmarshalResponsesRequest(
		[]byte(
			`{
		"model":"test",
		"input":[
			{"type":"tool_search_call","call_id":"call_ts_1","execution":"client","arguments":{"query":"tack issue","limit":2}},
			{"type":"tool_search_output","call_id":"call_ts_1","status":"completed","execution":"client","tools":[
				{"type":"namespace","name":"mcp__tack","description":"Tack","tools":[
					{"type":"function","name":"list_issues","parameters":{"type":"object"}}
				]}
			]},
			{"type":"custom_tool_call","call_id":"call_ap_1","name":"apply_patch","input":"*** Begin Patch\n*** End Patch"},
			{"type":"custom_tool_call_output","call_id":"call_ap_1","output":"Success. Updated 1 file."}
		],
		"tools":[
			{"type":"tool_search","execution":"client","description":"Search deferred tools","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},
			{"type":"custom","name":"apply_patch","description":"Edit files","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}}
		]
	}`,
		),
	)
	if err != nil {
		t.Fatal(err)
	}

	chat, dropped, failure := responsesRequestToChatRequest(request)
	if failure != nil || len(dropped) != 0 {
		t.Fatalf("projection failed: dropped=%v err=%v", dropped, failure)
	}

	if len(chat.Tools) != 3 {
		t.Fatalf("tools = %d, want 3 (%+v)", len(chat.Tools), chat.Tools)
	}

	projectedTack := adapteropenai.ProjectFunctionName("mcp__tack", "list_issues")
	if chat.Tools[0].Function.Name != "tool_search" ||
		chat.Tools[1].Function.Name != "apply_patch" ||
		chat.Tools[2].Function.Name != projectedTack {
		t.Fatalf("unexpected projected tools: %+v", chat.Tools)
	}

	if len(chat.Messages) != 4 ||
		chat.Messages[0].ToolCalls[0].Function.Name != "tool_search" ||
		chat.Messages[1].ToolCallID != "call_ts_1" ||
		chat.Messages[2].ToolCalls[0].Function.Name != "apply_patch" ||
		chat.Messages[3].ToolCallID != "call_ap_1" {
		t.Fatalf("unexpected projected messages: %+v", chat.Messages)
	}

	echo := adapteropenai.NewResponsesEcho(request)
	toolCalls := []adapteropenai.ToolCall{
		{
			Index: 0,
			ID:    "call_0",
			Type:  "function",
			Function: adapteropenai.ToolCallFunction{
				Name:      "tool_search",
				Arguments: `{"query":"tack issue","limit":2}`,
			},
		},
		{
			Index: 1,
			ID:    "call_1",
			Type:  "function",
			Function: adapteropenai.ToolCallFunction{
				Name:      "apply_patch",
				Arguments: `{"input":"*** Begin Patch\n*** End Patch"}`,
			},
		},
		{
			Index: 2,
			ID:    "call_2",
			Type:  "function",
			Function: adapteropenai.ToolCallFunction{
				Name:      projectedTack,
				Arguments: `{}`,
			},
		},
	}

	var params adapteropenai.ResponsesResponseParams
	params.ItemIDBase = "base1"
	params.Echo = &echo
	params.ToolCalls = toolCalls
	result := adapteropenai.BuildResponsesResponse(params)
	rawResult, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal buffered response: %v", err)
	}

	resultText := string(rawResult)

	for _, want := range []string{
		`"type":"tool_search_call"`,
		`"id":"tsc_base1_0"`,
		`"execution":"client"`,
		`"arguments":{"query":"tack issue","limit":2}`,
		`"type":"custom_tool_call"`,
		`"id":"ctc_base1_1"`,
		`"name":"apply_patch"`,
		`"input":"*** Begin Patch\n*** End Patch"`,
		`"namespace":"mcp__tack"`,
		`"name":"list_issues"`,
	} {
		if !strings.Contains(resultText, want) {
			t.Fatalf("buffered response missing %s: %s", want, resultText)
		}
	}

	recorder := httptest.NewRecorder()
	writer, err := newResponsesStreamWriter(recorder, "resp_test", "test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	writer.echo = &echo
	writer.begin()
	if err := writer.handleToolCalls(toolCalls); err != nil {
		t.Fatal(err)
	}

	var completed adapterprovider.Result
	completed.FinishReason = "tool_calls"
	writer.finish(completed)

	body := recorder.Body.String()

	for _, want := range []string{
		`"type":"tool_search_call"`,
		`"execution":"client"`,
		`"arguments":{"query":"tack issue","limit":2}`,
		`"type":"custom_tool_call"`,
		`"name":"apply_patch"`,
		`"input":"*** Begin Patch\n*** End Patch"`,
		`"namespace":"mcp__tack"`,
		`"name":"list_issues"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("streamed SSE missing %s: %s", want, body)
		}
	}

	if strings.Contains(body, projectedTack) {
		t.Fatalf("streamed SSE leaked projected name %s: %s", projectedTack, body)
	}
}
