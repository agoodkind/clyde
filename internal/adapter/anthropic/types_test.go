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
