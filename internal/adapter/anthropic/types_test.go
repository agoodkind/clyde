package anthropic

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestContentBlockThinkingFieldSerializes anchors the Anthropic wire contract
// for the thinking content block. Anthropic rejects a thinking block whose
// body is missing with `messages.N.content.M.thinking.thinking: Field required`,
// so the wire ContentBlock must serialize the Thinking field as a top-level
// "thinking" key alongside "type":"thinking".
func TestContentBlockThinkingFieldSerializes(t *testing.T) {
	t.Parallel()
	block := ContentBlock{Type: "thinking", Thinking: "x"}
	out, err := json.Marshal(block)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	got := string(out)
	if !strings.Contains(got, `"thinking":"x"`) {
		t.Fatalf("expected thinking body in wire JSON, got %q", got)
	}

	if !strings.Contains(got, `"type":"thinking"`) {
		t.Fatalf("expected type=thinking in wire JSON, got %q", got)
	}
}

// TestRequestSamplingFieldsSerializeWhenSet asserts the optional
// sampling and stop-sequence knobs land on the wire under their
// Anthropic key names when the caller sets them.
func TestRequestSamplingFieldsSerializeWhenSet(t *testing.T) {
	t.Parallel()
	temperature := 0.4
	topP := 0.9
	req := Request{
		Model: "claude-x",
		Messages: []Message{
			{Role: "user", Content: []ContentBlock{{Type: "text", Text: "hi"}}},
		},
		MaxTokens:     16,
		Temperature:   &temperature,
		TopP:          &topP,
		StopSequences: []string{"STOP"},
	}
	out, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	got := string(out)
	if !strings.Contains(got, `"temperature":0.4`) {
		t.Fatalf("expected temperature in wire JSON, got %q", got)
	}

	if !strings.Contains(got, `"top_p":0.9`) {
		t.Fatalf("expected top_p in wire JSON, got %q", got)
	}

	if !strings.Contains(got, `"stop_sequences":["STOP"]`) {
		t.Fatalf("expected stop_sequences in wire JSON, got %q", got)
	}
}

// TestRequestSamplingFieldsAbsentOmitsKeys asserts the additive,
// present-only contract: with no sampling or stop set, the marshaled
// request carries none of the three keys.
func TestRequestSamplingFieldsAbsentOmitsKeys(t *testing.T) {
	t.Parallel()
	req := Request{
		Model:     "claude-x",
		Messages:  []Message{{Role: "user", Content: []ContentBlock{{Type: "text", Text: "hi"}}}},
		MaxTokens: 16,
	}
	out, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	got := string(out)

	for _, key := range []string{"temperature", "top_p", "stop_sequences"} {
		if strings.Contains(got, key) {
			t.Fatalf("absent sampling field %q leaked into wire JSON: %q", key, got)
		}
	}
}

// TestRequestSamplingFieldsRoundTrip asserts the UnmarshalJSON mirror
// decodes the three fields back into the typed Request.
func TestRequestSamplingFieldsRoundTrip(t *testing.T) {
	t.Parallel()
	raw := []byte(
		`{"model":"claude-x","messages":[],"max_tokens":16,"temperature":0.4,"top_p":0.9,"stop_sequences":["a","b"]}`,
	)
	var req Request
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if req.Temperature == nil || *req.Temperature != 0.4 {
		t.Fatalf("Temperature = %v want 0.4", req.Temperature)
	}

	if req.TopP == nil || *req.TopP != 0.9 {
		t.Fatalf("TopP = %v want 0.9", req.TopP)
	}

	if len(req.StopSequences) != 2 || req.StopSequences[0] != "a" || req.StopSequences[1] != "b" {
		t.Fatalf("StopSequences = %v want [a b]", req.StopSequences)
	}
}

// TestRequestRoundTripsDataFlowDiagnosticsSafeguardsThreadAndOutputFormat
// verifies lossless JSON round-tripping and clean omission for data_flow,
// diagnostics, safeguards, thread, thinking.display, and output_config.format.
func TestRequestRoundTripsDataFlowDiagnosticsSafeguardsThreadAndOutputFormat(t *testing.T) {
	t.Parallel()

	t.Run(
		"full payload preserves every field verbatim",
		func(t *testing.T) {
			t.Parallel()
			raw := []byte(
				`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}],"max_tokens":1024,"stream":true,` +
					`"output_config":{"effort":"high","format":{"type":"json_schema"}},` +
					`"thinking":{"type":"adaptive","display":"summarized"},` +
					`"data_flow":{"session":{"id":"sess_1"},"complete":true,"previous_message_ids":["msg_1"],"edges":[],"derived_from":[],"connectors":[{"id":"c1"}]},` +
					`"diagnostics":{"previous_message_id":"msg_1"},` +
					`"safeguards":{"mode":"strict"},` +
					`"thread":{"type":"main","previous_message_id":"msg_1"}}`,
			)

			var req Request
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}

			if req.OutputConfig == nil || req.OutputConfig.Effort != "high" {
				t.Fatalf("OutputConfig = %+v, want effort=high", req.OutputConfig)
			}

			if string(req.OutputConfig.Format) != `{"type":"json_schema"}` {
				t.Fatalf(
					"OutputConfig.Format = %s, want {\"type\":\"json_schema\"}",
					req.OutputConfig.Format,
				)
			}

			if req.Thinking == nil || req.Thinking.Type != "adaptive" ||
				req.Thinking.Display != "summarized" {
				t.Fatalf("Thinking = %+v, want adaptive/summarized", req.Thinking)
			}

			if req.DataFlow == nil {
				t.Fatal("DataFlow is nil, want non-nil")
			}

			if string(req.DataFlow.Session) != `{"id":"sess_1"}` {
				t.Fatalf("DataFlow.Session = %s, want {\"id\":\"sess_1\"}", req.DataFlow.Session)
			}

			if req.DataFlow.Complete == nil || !*req.DataFlow.Complete {
				t.Fatalf("DataFlow.Complete = %v, want true", req.DataFlow.Complete)
			}

			if len(req.DataFlow.PreviousMessageIDs) != 1 ||
				req.DataFlow.PreviousMessageIDs[0] != "msg_1" {
				t.Fatalf(
					"DataFlow.PreviousMessageIDs = %v, want [msg_1]",
					req.DataFlow.PreviousMessageIDs,
				)
			}

			if string(req.DataFlow.Edges) != `[]` {
				t.Fatalf("DataFlow.Edges = %s, want []", req.DataFlow.Edges)
			}

			if string(req.DataFlow.DerivedFrom) != `[]` {
				t.Fatalf("DataFlow.DerivedFrom = %s, want []", req.DataFlow.DerivedFrom)
			}

			if string(req.DataFlow.Connectors) != `[{"id":"c1"}]` {
				t.Fatalf(
					"DataFlow.Connectors = %s, want [{\"id\":\"c1\"}]",
					req.DataFlow.Connectors,
				)
			}

			if req.Diagnostics == nil || req.Diagnostics.PreviousMessageID == nil ||
				*req.Diagnostics.PreviousMessageID != "msg_1" {
				t.Fatalf("Diagnostics = %+v, want previous_message_id=msg_1", req.Diagnostics)
			}

			if string(req.Safeguards) != `{"mode":"strict"}` {
				t.Fatalf("Safeguards = %s, want {\"mode\":\"strict\"}", req.Safeguards)
			}

			if req.Thread == nil || req.Thread.Type != "main" ||
				req.Thread.PreviousMessageID != "msg_1" {
				t.Fatalf("Thread = %+v, want type=main previous_message_id=msg_1", req.Thread)
			}

			out, err := json.Marshal(req)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			if string(out) != string(raw) {
				t.Fatalf("round-trip mismatch:\ngot:  %s\nwant: %s", out, raw)
			}
		},
	)

	t.Run(
		"explicit null diagnostics and empty previous_message_ids",
		func(t *testing.T) {
			t.Parallel()
			raw := []byte(
				`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}],"max_tokens":16,"stream":false,` +
					`"data_flow":{"previous_message_ids":[]},` +
					`"diagnostics":{"previous_message_id":null}}`,
			)

			var req Request
			if err := json.Unmarshal(raw, &req); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}

			if req.DataFlow == nil {
				t.Fatal("DataFlow is nil, want non-nil")
			}

			if req.DataFlow.PreviousMessageIDs == nil || len(req.DataFlow.PreviousMessageIDs) != 0 {
				t.Fatalf(
					"DataFlow.PreviousMessageIDs = %#v, want empty non-nil slice",
					req.DataFlow.PreviousMessageIDs,
				)
			}

			if req.Diagnostics == nil || req.Diagnostics.PreviousMessageID != nil {
				t.Fatalf(
					"Diagnostics = %+v, want non-nil Diagnostics with nil PreviousMessageID",
					req.Diagnostics,
				)
			}

			out, err := json.Marshal(req)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			got := string(out)
			if !strings.Contains(got, `"diagnostics":{"previous_message_id":null}`) {
				t.Fatalf("expected explicit null in diagnostics, got %s", got)
			}

			if !strings.Contains(got, `"data_flow":{"previous_message_ids":[]}`) {
				t.Fatalf("expected empty array in data_flow.previous_message_ids, got %s", got)
			}

			// Also verify Go-constructed DataFlow with nil PreviousMessageIDs emits [].
			nilSliceReq := Request{
				Model: "claude-sonnet-4-6",
				Messages: []Message{
					{Role: "user", Content: []ContentBlock{{Type: "text", Text: "hi"}}},
				},
				MaxTokens:   16,
				DataFlow:    &DataFlow{},
				Diagnostics: &Diagnostics{},
			}
			nilOut, err := json.Marshal(nilSliceReq)
			if err != nil {
				t.Fatalf("marshal Go-constructed request: %v", err)
			}

			nilGot := string(nilOut)
			if !strings.Contains(nilGot, `"data_flow":{"previous_message_ids":[]}`) {
				t.Fatalf("expected [] for nil PreviousMessageIDs, got %s", nilGot)
			}

			if !strings.Contains(nilGot, `"diagnostics":{"previous_message_id":null}`) {
				t.Fatalf("expected explicit null for nil PreviousMessageID, got %s", nilGot)
			}
		},
	)

	t.Run(
		"minimal request omits all optional fields",
		func(t *testing.T) {
			t.Parallel()
			req := Request{
				Model: "claude-sonnet-4-6",
				Messages: []Message{
					{Role: "user", Content: []ContentBlock{{Type: "text", Text: "hi"}}},
				},
				MaxTokens: 16,
			}

			out, err := json.Marshal(req)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			got := string(out)

			for _, key := range []string{
				`"data_flow"`,
				`"diagnostics"`,
				`"safeguards"`,
				`"thread"`,
				`"output_config"`,
				`"thinking"`,
			} {
				if strings.Contains(got, key) {
					t.Fatalf("absent field %s leaked into wire JSON: %s", key, got)
				}
			}
		},
	)
}

// TestToolCapabilitiesRoundTrip verifies lossless JSON round-tripping for
// tool_result.is_error, tool_use.caller, tool defer_loading and
// eager_input_streaming, native advisor_20260301 tool definitions omitting
// input_schema, and tool_addition content blocks.
func TestToolCapabilitiesRoundTrip(t *testing.T) {
	t.Parallel()

	t.Run(
		"tool_result preserves explicit is_error true and false",
		func(t *testing.T) {
			t.Parallel()
			raw := []byte(
				`{"role":"user","content":[` +
					`{"type":"tool_result","tool_use_id":"toolu_err","content":"command failed","is_error":true},` +
					`{"type":"tool_result","tool_use_id":"toolu_ok","content":"ok","is_error":false},` +
					`{"type":"tool_result","tool_use_id":"toolu_unset","content":"done"}` +
					`]}`,
			)

			var msg Message
			if err := json.Unmarshal(raw, &msg); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}

			if len(msg.Content) != 3 {
				t.Fatalf("len(Content) = %d, want 3", len(msg.Content))
			}

			if msg.Content[0].IsError == nil || !*msg.Content[0].IsError {
				t.Fatalf("Content[0].IsError = %v, want true", msg.Content[0].IsError)
			}

			if msg.Content[1].IsError == nil || *msg.Content[1].IsError {
				t.Fatalf("Content[1].IsError = %v, want false", msg.Content[1].IsError)
			}

			if msg.Content[2].IsError != nil {
				t.Fatalf("Content[2].IsError = %v, want nil", msg.Content[2].IsError)
			}

			out, err := json.Marshal(msg)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			if string(out) != string(raw) {
				t.Fatalf("round-trip mismatch:\ngot:  %s\nwant: %s", out, raw)
			}
		},
	)

	t.Run(
		"tool_use preserves caller",
		func(t *testing.T) {
			t.Parallel()
			raw := []byte(
				`{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"},"caller":{"type":"direct"}}`,
			)

			var block ContentBlock
			if err := json.Unmarshal(raw, &block); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}

			if block.Caller == nil || block.Caller.Type != "direct" || block.Caller.ToolID != "" {
				t.Fatalf("Caller = %+v, want type=direct", block.Caller)
			}

			out, err := json.Marshal(block)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			if string(out) != string(raw) {
				t.Fatalf("round-trip mismatch:\ngot:  %s\nwant: %s", out, raw)
			}
		},
	)

	t.Run(
		"tool preserves defer_loading and eager_input_streaming",
		func(t *testing.T) {
			t.Parallel()
			raw := []byte(
				`{"name":"Read","description":"Read file","input_schema":{"type":"object"},"defer_loading":true,"eager_input_streaming":true}`,
			)

			var tool Tool
			if err := json.Unmarshal(raw, &tool); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}

			if tool.DeferLoading == nil || !*tool.DeferLoading {
				t.Fatalf("DeferLoading = %v, want true", tool.DeferLoading)
			}

			if tool.EagerInputStreaming == nil || !*tool.EagerInputStreaming {
				t.Fatalf("EagerInputStreaming = %v, want true", tool.EagerInputStreaming)
			}

			out, err := json.Marshal(tool)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			if string(out) != string(raw) {
				t.Fatalf("round-trip mismatch:\ngot:  %s\nwant: %s", out, raw)
			}
		},
	)

	t.Run(
		"native advisor_20260301 tool omits input_schema",
		func(t *testing.T) {
			t.Parallel()
			raw := []byte(
				`{"type":"advisor_20260301","name":"advisor","defer_loading":true,"model":"claude-opus-4-6","max_uses":3}`,
			)

			var tool Tool
			if err := json.Unmarshal(raw, &tool); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}

			if tool.Type != "advisor_20260301" || tool.Name != "advisor" {
				t.Fatalf("tool = %+v, want type=advisor_20260301 name=advisor", tool)
			}

			if tool.Model != "claude-opus-4-6" {
				t.Fatalf("Model = %q, want claude-opus-4-6", tool.Model)
			}

			if tool.MaxUses == nil || *tool.MaxUses != 3 {
				t.Fatalf("MaxUses = %v, want 3", tool.MaxUses)
			}

			if tool.DeferLoading == nil || !*tool.DeferLoading {
				t.Fatalf("DeferLoading = %v, want true", tool.DeferLoading)
			}

			out, err := json.Marshal(tool)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			if strings.Contains(string(out), `"input_schema"`) {
				t.Fatalf("advisor tool leaked input_schema: %s", out)
			}

			if string(out) != string(raw) {
				t.Fatalf("round-trip mismatch:\ngot:  %s\nwant: %s", out, raw)
			}
		},
	)

	t.Run(
		"tool_addition content block carries tool definition",
		func(t *testing.T) {
			t.Parallel()
			raw := []byte(
				`{"type":"tool_addition","tool":{"name":"Grep","description":"Search files","input_schema":{"type":"object"},"defer_loading":false}}`,
			)

			var block ContentBlock
			if err := json.Unmarshal(raw, &block); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}

			if block.Type != "tool_addition" || block.Tool == nil {
				t.Fatalf("block = %+v, want type=tool_addition with non-nil Tool", block)
			}

			if block.Tool.Name != "Grep" || block.Tool.DeferLoading == nil ||
				*block.Tool.DeferLoading {
				t.Fatalf("block.Tool = %+v, want Grep with defer_loading=false", block.Tool)
			}

			out, err := json.Marshal(block)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			if string(out) != string(raw) {
				t.Fatalf("round-trip mismatch:\ngot:  %s\nwant: %s", out, raw)
			}
		},
	)
}
