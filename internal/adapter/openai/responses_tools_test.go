package openai

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSplitResponsesToolsKeepsFunctionDropsBuiltins(t *testing.T) {
	t.Parallel()

	raw := json.RawMessage(
		`[` +
			`{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}},` +
			`{"type":"web_search"},` +
			`{"type":"tool_search","execution":"server","description":"server search"}` +
			`]`,
	)
	functionTools, droppedTypes := SplitResponsesTools(raw)
	if len(functionTools) != 1 {
		t.Fatalf("function tools = %d, want 1 (%+v)", len(functionTools), functionTools)
	}

	if functionTools[0].Type != "function" || functionTools[0].Function.Name != "lookup" {
		t.Fatalf("kept tool = %+v, want function lookup", functionTools[0])
	}

	if strings.Join(droppedTypes, ",") != "web_search,tool_search" {
		t.Fatalf("dropped types = %v, want [web_search tool_search]", droppedTypes)
	}
}

func TestSplitResponsesToolsProjectsClientToolSearchCustomAndDiscovered(t *testing.T) {
	t.Parallel()

	raw := json.RawMessage(
		`[` +
			`{"type":"tool_search","execution":"client","description":"Search deferred tools","parameters":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},` +
			`{"type":"custom","name":"apply_patch","description":"Edit files","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}},` +
			`{"type":"custom","name":"weather","description":"Schema custom","input_schema":{"type":"object","properties":{"zip":{"type":"string"}}}},` +
			`{"type":"namespace","name":"editor","description":"Editor tools","tools":[{"type":"custom","name":"patch","description":"Patch buffer"}]}` +
			`]`,
	)
	discovered := []json.RawMessage{
		json.RawMessage(
			`[{"type":"namespace","name":"mcp__tack","description":"Tack","tools":[{"type":"function","name":"list_issues","parameters":{"type":"object"}}]}]`,
		),
		// Duplicate discovered tool must be deduplicated.
		json.RawMessage(
			`[{"type":"namespace","name":"mcp__tack","description":"Tack","tools":[{"type":"function","name":"list_issues","parameters":{"type":"object"}}]}]`,
		),
	}

	tools, dropped := SplitResponsesToolsWithDiscovered(raw, discovered)
	if len(dropped) != 0 {
		t.Fatalf("dropped = %v, want none", dropped)
	}

	if len(tools) != 5 {
		t.Fatalf("tools = %d, want 5 (%+v)", len(tools), tools)
	}

	if tools[0].Function.Name != "tool_search" ||
		tools[1].Function.Name != "apply_patch" ||
		tools[2].Function.Name != "weather" ||
		tools[3].Function.Name != ProjectFunctionName("editor", "patch") ||
		tools[4].Function.Name != ProjectFunctionName("mcp__tack", "list_issues") {
		t.Fatalf("unexpected projected tool names: %+v", tools)
	}
}

func TestResponsesInputMessageToolSearchAndCustom(t *testing.T) {
	t.Parallel()

	var searchCall ResponsesInputMessage
	if err := json.Unmarshal(
		[]byte(
			`{"type":"tool_search_call","call_id":"call_ts_1","execution":"client","arguments":{"query":"tack","limit":2}}`,
		),
		&searchCall,
	); err != nil {
		t.Fatalf("unmarshal tool_search_call: %v", err)
	}

	msg, ok, err := searchCall.ToolMessage()
	if err != nil || !ok || msg.Role != "assistant" || len(msg.ToolCalls) != 1 ||
		msg.ToolCalls[0].Function.Name != "tool_search" ||
		msg.ToolCalls[0].Function.Arguments != `{"query":"tack","limit":2}` {
		t.Fatalf("tool_search_call message = %+v (ok=%v, err=%v)", msg, ok, err)
	}

	var searchOut ResponsesInputMessage
	if err := json.Unmarshal(
		[]byte(
			`{"type":"tool_search_output","call_id":"call_ts_1","status":"completed","execution":"client","tools":[{"type":"namespace","name":"mcp__tack","tools":[{"type":"function","name":"list_issues","parameters":{"type":"object"}}]}]}`,
		),
		&searchOut,
	); err != nil {
		t.Fatalf("unmarshal tool_search_output: %v", err)
	}

	outMsg, ok, err := searchOut.ToolMessage()
	if err != nil || !ok || outMsg.Role != "tool" || outMsg.ToolCallID != "call_ts_1" ||
		!strings.Contains(string(outMsg.Content), ProjectFunctionName("mcp__tack", "list_issues")) {
		t.Fatalf("tool_search_output message = %+v (ok=%v, err=%v)", outMsg, ok, err)
	}

	var customCall ResponsesInputMessage
	if err := json.Unmarshal(
		[]byte(
			`{"type":"custom_tool_call","call_id":"call_ap_1","name":"apply_patch","input":"*** Begin Patch\n*** End Patch"}`,
		),
		&customCall,
	); err != nil {
		t.Fatalf("unmarshal custom_tool_call: %v", err)
	}

	customMsg, ok, err := customCall.ToolMessage()
	if err != nil || !ok || customMsg.Role != "assistant" || len(customMsg.ToolCalls) != 1 ||
		customMsg.ToolCalls[0].Function.Name != "apply_patch" ||
		ExtractCustomToolInput(
			customMsg.ToolCalls[0].Function.Arguments,
		) != "*** Begin Patch\n*** End Patch" {
		t.Fatalf("custom_tool_call message = %+v (ok=%v, err=%v)", customMsg, ok, err)
	}

	var customOut ResponsesInputMessage
	if err := json.Unmarshal(
		[]byte(
			`{"type":"custom_tool_call_output","call_id":"call_ap_1","output":"Success. Updated 1 file."}`,
		),
		&customOut,
	); err != nil {
		t.Fatalf("unmarshal custom_tool_call_output: %v", err)
	}

	customOutMsg, ok, err := customOut.ToolMessage()
	if err != nil || !ok || customOutMsg.Role != "tool" || customOutMsg.ToolCallID != "call_ap_1" {
		t.Fatalf("custom_tool_call_output message = %+v (ok=%v, err=%v)", customOutMsg, ok, err)
	}
}

func TestResponsesEchoRestoresToolSearchCustomAndDiscoveredNamespace(t *testing.T) {
	t.Parallel()

	rr := ResponsesRequest{
		Tools: json.RawMessage(
			`[` +
				`{"type":"tool_search","execution":"client","description":"Search"},` +
				`{"type":"custom","name":"apply_patch","description":"Edit"}` +
				`]`,
		),
		Input: json.RawMessage(
			`[{"type":"tool_search_output","call_id":"call_1","status":"completed","execution":"client","tools":[{"type":"namespace","name":"mcp__tack","tools":[{"type":"function","name":"list_issues","parameters":{"type":"object"}}]}]}]`,
		),
	}

	echo := NewResponsesEcho(rr)

	tsItem := ResponsesOutputItem{
		Type:      "function_call",
		ID:        "fc_abc_0",
		CallID:    "call_abc_0",
		Name:      "tool_search",
		Arguments: `{"query":"tack","limit":2}`,
		Status:    ResponsesOutputItemStatusCompleted,
	}
	echo.RestoreFunction(&tsItem)
	tsRaw, err := json.Marshal(tsItem)
	if err != nil {
		t.Fatalf("marshal tool_search_call: %v", err)
	}

	if !strings.Contains(string(tsRaw), `"type":"tool_search_call"`) ||
		!strings.Contains(string(tsRaw), `"id":"tsc_abc_0"`) ||
		!strings.Contains(string(tsRaw), `"execution":"client"`) ||
		!strings.Contains(string(tsRaw), `"arguments":{"query":"tack","limit":2}`) {
		t.Fatalf("tool_search_call json = %s", string(tsRaw))
	}

	apItem := ResponsesOutputItem{
		Type:      "function_call",
		ID:        "fc_abc_1",
		CallID:    "call_abc_1",
		Name:      "apply_patch",
		Arguments: `{"input":"*** Begin Patch\n*** End Patch"}`,
		Status:    ResponsesOutputItemStatusCompleted,
	}
	echo.RestoreFunction(&apItem)
	apRaw, err := json.Marshal(apItem)
	if err != nil {
		t.Fatalf("marshal custom_tool_call: %v", err)
	}

	if !strings.Contains(string(apRaw), `"type":"custom_tool_call"`) ||
		!strings.Contains(string(apRaw), `"id":"ctc_abc_1"`) ||
		!strings.Contains(string(apRaw), `"name":"apply_patch"`) ||
		!strings.Contains(string(apRaw), `"input":"*** Begin Patch\n*** End Patch"`) {
		t.Fatalf("custom_tool_call json = %s", string(apRaw))
	}

	nsItem := ResponsesOutputItem{
		Type:      "function_call",
		ID:        "fc_abc_2",
		CallID:    "call_abc_2",
		Name:      ProjectFunctionName("mcp__tack", "list_issues"),
		Arguments: `{}`,
		Status:    ResponsesOutputItemStatusCompleted,
	}
	echo.RestoreFunction(&nsItem)
	if nsItem.Type != "function_call" || nsItem.Namespace != "mcp__tack" ||
		nsItem.Name != "list_issues" {
		t.Fatalf("discovered namespace item = %+v", nsItem)
	}
}

func TestSplitResponsesToolsKeepsFlattenedFunction(t *testing.T) {
	t.Parallel()

	raw := json.RawMessage(`[{"type":"function","name":"ReadFile","parameters":{"type":"object"}}]`)
	functionTools, droppedTypes := SplitResponsesTools(raw)
	if len(functionTools) != 1 || functionTools[0].Function.Name != "ReadFile" {
		t.Fatalf("function tools = %+v, want ReadFile", functionTools)
	}

	if len(droppedTypes) != 0 {
		t.Fatalf("dropped types = %v, want none", droppedTypes)
	}
}

func TestSplitResponsesToolsKeepsTopLevelNameSchema(t *testing.T) {
	t.Parallel()

	raw := json.RawMessage(`[{"name":"weather","input_schema":{"type":"object"}}]`)
	functionTools, droppedTypes := SplitResponsesTools(raw)
	if len(functionTools) != 1 || functionTools[0].Function.Name != "weather" {
		t.Fatalf("function tools = %+v, want weather", functionTools)
	}

	if len(droppedTypes) != 0 {
		t.Fatalf("dropped types = %v, want none", droppedTypes)
	}
}

func TestSplitResponsesToolsEmptyAndNil(t *testing.T) {
	t.Parallel()

	for _, raw := range []json.RawMessage{
		nil,
		json.RawMessage(""),
		json.RawMessage("[]"),
		json.RawMessage("null"),
	} {
		functionTools, droppedTypes := SplitResponsesTools(raw)
		if functionTools != nil || droppedTypes != nil {
			t.Fatalf(
				"raw %q -> (%v, %v), want (nil, nil)",
				string(raw),
				functionTools,
				droppedTypes,
			)
		}
	}
}

func TestSplitResponsesToolsMalformedEntry(t *testing.T) {
	t.Parallel()

	raw := json.RawMessage(`["not an object"]`)
	functionTools, droppedTypes := SplitResponsesTools(raw)
	if len(functionTools) != 0 {
		t.Fatalf("function tools = %+v, want none", functionTools)
	}

	if strings.Join(droppedTypes, ",") != "malformed" {
		t.Fatalf("dropped types = %v, want [malformed]", droppedTypes)
	}
}

func TestSplitResponsesToolsClampsUnknownDroppedType(t *testing.T) {
	t.Parallel()

	// An arbitrary client-supplied tool type must never be reflected into a
	// dropped label, because the label flows into a compatibility warning and
	// warnings must not carry request values. Unknown kinds clamp to a fixed
	// "unsupported" label; recognized kinds keep their stable discriminator.
	raw := json.RawMessage(`[{"type":"totally-made-up-xyz"},{"type":"file_search"}]`)
	functionTools, droppedTypes := SplitResponsesTools(raw)
	if len(functionTools) != 0 {
		t.Fatalf("function tools = %+v, want none", functionTools)
	}

	if strings.Join(droppedTypes, ",") != "unsupported,file_search" {
		t.Fatalf("dropped types = %v, want [unsupported file_search]", droppedTypes)
	}
}

func TestSplitResponsesToolsUnnamedEntry(t *testing.T) {
	t.Parallel()

	raw := json.RawMessage(`[{"parameters":{"type":"object"}}]`)
	functionTools, droppedTypes := SplitResponsesTools(raw)
	if len(functionTools) != 0 {
		t.Fatalf("function tools = %+v, want none", functionTools)
	}

	if strings.Join(droppedTypes, ",") != "unnamed" {
		t.Fatalf("dropped types = %v, want [unnamed]", droppedTypes)
	}
}

func TestResponsesInputReasoningMessage(t *testing.T) {
	t.Parallel()

	t.Run(
		"summary text",
		func(t *testing.T) {
			t.Parallel()

			var item ResponsesInputMessage
			raw := `{"type":"reasoning","summary":[{"type":"summary_text","text":"Check git status first."}]}`
			if err := json.Unmarshal([]byte(raw), &item); err != nil {
				t.Fatalf("unmarshal reasoning item: %v", err)
			}

			msg, ok := item.ReasoningMessage()
			if !ok {
				t.Fatal("ReasoningMessage() = false, want true")
			}

			if msg.Role != "assistant" || msg.Reasoning != "Check git status first." {
				t.Fatalf(
					"got (%q, %q), want (assistant, Check git status first.)",
					msg.Role,
					msg.Reasoning,
				)
			}
		},
	)

	t.Run(
		"prefers content over summary",
		func(t *testing.T) {
			t.Parallel()

			var item ResponsesInputMessage
			raw := `{"type":"reasoning","summary":[{"type":"summary_text","text":"Short summary"}],"content":[{"type":"reasoning_text","text":"Full reasoning step 1."},{"type":"text","text":"Full reasoning step 2."}]}`
			if err := json.Unmarshal([]byte(raw), &item); err != nil {
				t.Fatalf("unmarshal reasoning item: %v", err)
			}

			msg, ok := item.ReasoningMessage()
			if !ok {
				t.Fatal("ReasoningMessage() = false, want true")
			}

			want := "Full reasoning step 1.\n\nFull reasoning step 2."
			if msg.Reasoning != want {
				t.Fatalf("Reasoning = %q, want %q", msg.Reasoning, want)
			}
		},
	)

	t.Run(
		"skips empty or encrypted-only reasoning",
		func(t *testing.T) {
			t.Parallel()

			var item ResponsesInputMessage
			raw := `{"type":"reasoning","summary":[],"encrypted_content":"opaque-blob"}`
			if err := json.Unmarshal([]byte(raw), &item); err != nil {
				t.Fatalf("unmarshal reasoning item: %v", err)
			}

			if _, ok := item.ReasoningMessage(); ok {
				t.Fatal("ReasoningMessage() = true, want false for encrypted-only reasoning")
			}
		},
	)
}

func TestExtractDiscoveredToolsFromInputIncludesAdditionalTools(t *testing.T) {
	t.Parallel()

	input := json.RawMessage(
		`[
		{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"extra_tool","parameters":{"type":"object"}}]},
		{"type":"tool_search_output","call_id":"call_1","tools":[{"type":"custom","name":"apply_patch"}]}
	]`,
	)

	discovered := ExtractDiscoveredToolsFromInput(input)
	if len(discovered) != 2 {
		t.Fatalf("discovered batches = %d, want 2", len(discovered))
	}

	tools, dropped := SplitResponsesToolsWithDiscovered(nil, discovered)
	if len(dropped) != 0 {
		t.Fatalf("dropped = %v, want none", dropped)
	}

	if len(tools) != 2 || tools[0].Function.Name != "extra_tool" ||
		tools[1].Function.Name != "apply_patch" {
		t.Fatalf("tools = %+v, want [extra_tool apply_patch]", tools)
	}
}

func TestResponsesCallLessToolOutputMapsToUserMessage(t *testing.T) {
	t.Parallel()

	delegation := `<codex_delegation>` +
		`<source_thread_id>01a2bee3-6ff2-7f50-a607-11bacd1c8950</source_thread_id>` +
		`<input>MAPLE-472</input></codex_delegation>`

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "function_call_output without call_id",
			raw: `{"type":"function_call_output","id":"fco_1",` +
				`"name":"send_message_to_thread","namespace":"codex_tui",` +
				`"output":"` + delegation + `"}`,
		},
		{
			name: "custom_tool_call_output with blank call_id",
			raw: `{"type":"custom_tool_call_output","call_id":"   ",` +
				`"output":"` + delegation + `"}`,
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()

				var item ResponsesInputMessage
				if err := json.Unmarshal([]byte(tc.raw), &item); err != nil {
					t.Fatalf("unmarshal input: %v", err)
				}

				msg, ok, err := item.ToolMessage()
				if err != nil || !ok {
					t.Fatalf("ToolMessage() = (%+v, %v, %v), want ok with nil error", msg, ok, err)
				}

				if msg.Role != "user" {
					t.Fatalf("Role = %q, want %q", msg.Role, "user")
				}

				if msg.ToolCallID != "" {
					t.Fatalf("ToolCallID = %q, want empty", msg.ToolCallID)
				}

				if got := FlattenContent(msg.Content); got != delegation {
					t.Fatalf("Content = %q, want %q", got, delegation)
				}
			},
		)
	}
}
