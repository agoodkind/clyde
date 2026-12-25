package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/replay"
)

func TestResponsesReplaysToolSignaturesAcrossRounds(t *testing.T) {
	for _, tc := range []struct {
		name, listener, thread, secondSignature string
		stream                                  bool
	}{
		{"codex stream", "openai", "thread-a", "signature-two", true},
		{"only first call signed", "openai", "", "", true},
		{"anonymous collected", "openai", "", "signature-two", false},
		{"cursor stream", "cursor", "thread-a", "signature-two", true},
		{"cursor collected", "cursor", "thread-a", "signature-two", false},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				probe := responsesReplayProbe{
					store:    testReplyStore(t),
					listener: tc.listener,
					stream:   tc.stream,
				}
				first, initial := probe.post(t, tc.thread, "", lookupParts(tc.secondSignature))
				if len(first) != 3 || first[0].Type != "message" ||
					first[1].Namespace != "files" || first[1].Name != "lookup" ||
					first[1].CallID == "" || first[2].CallID == "" || first[2].CallID == first[1].CallID {
					t.Fatal("expected text and two distinct public calls, including files.lookup")
				}

				history := replayWithResults(t, first)
				second, middle := probe.post(
					t,
					tc.thread,
					history,
					`{"functionCall":{"name":"check","args":{"k":3}},"thoughtSignature":"signature-three"}`,
				)
				if len(second) != 1 || second[0].Type != "function_call" {
					t.Fatal("expected a tool-only reply in the second round")
				}

				_, final := probe.post(
					t,
					tc.thread,
					history+replayWithResults(t, second),
					`{"text":"done"}`,
				)

				want := []signedReplayCall{
					{first[1].CallID, "signature-one"},
					{first[2].CallID, tc.secondSignature},
					{second[0].CallID, "signature-three"},
				}
				if !slices.Equal(middle.calls, want[:2]) || !slices.Equal(final.calls, want) {
					t.Fatal(
						"each tool result must retain the original signature on the matching call",
					)
				}

				if initial.session == "" || initial.session != middle.session ||
					initial.session != final.session {
					t.Fatal("tool results changed the upstream conversation")
				}
			},
		)
	}
}

func TestResponsesReplaysToolSignaturesForCustomAndToolSearch(t *testing.T) {
	probe := responsesReplayProbe{store: testReplyStore(t), listener: "openai", stream: true}
	parts := `{"functionCall":{"name":"apply_patch","args":{"input": "*** Begin Patch\n<tag>&val\n*** End Patch"}},"thoughtSignature":"sig-apply-patch"},` +
		`{"functionCall":{"name":"tool_search","args":{"query": "tack", "limit": 2}},"thoughtSignature":"sig-tool-search"}`

	first, _ := probe.post(t, "custom-thread", "", parts)
	if len(first) != 2 ||
		first[0].Type != openai.ResponsesInputTypeCustomToolCall ||
		first[1].Type != openai.ResponsesInputTypeToolSearchCall {
		t.Fatalf("unexpected first turn output: %+v", first)
	}

	// Simulate Codex re-serializing tool_search_call arguments with sorted keys and no spaces.
	history := fmt.Sprintf(
		`,{"type":"custom_tool_call","call_id":%q,"name":"apply_patch","input":"*** Begin Patch\n<tag>&val\n*** End Patch"}`+
			`,{"type":"tool_search_call","call_id":%q,"execution":"client","arguments":{"limit":2,"query":"tack"}}`+
			`,{"type":"custom_tool_call_output","call_id":%q,"output":"Success."}`+
			`,{"type":"tool_search_output","call_id":%q,"status":"completed","execution":"client","tools":[]}`,
		first[0].CallID,
		first[1].CallID,
		first[0].CallID,
		first[1].CallID,
	)

	_, wire := probe.post(t, "custom-thread", history, `{"text":"done"}`)
	want := []signedReplayCall{
		{first[0].CallID, "sig-apply-patch"},
		{first[1].CallID, "sig-tool-search"},
	}
	if !slices.Equal(wire.calls, want) {
		t.Fatalf("replayed signatures = %+v, want %+v", wire.calls, want)
	}
}

func TestResponsesWithholdsSignaturesForUnmatchedCalls(t *testing.T) {
	probe := responsesReplayProbe{store: testReplyStore(t), listener: "openai", stream: true}
	output, _ := probe.post(t, "source", "", lookupParts("signature-two"))
	if len(output) != 3 {
		t.Fatal("expected text and two tool calls")
	}

	text, first, second := output[0], output[1], output[2]
	newID, newName, newNamespace, newArgs := first, first, first, second
	newID.CallID = "call_changed_0"
	newName.Name = "other"
	newNamespace.Namespace = "other"
	newArgs.Arguments = `{"k":99}`

	for _, tc := range []struct {
		name, thread string
		items        []openai.ResponsesOutputItem
	}{
		{"different thread", "other", output},
		{"omitted thread", "", output},
		{"missing call", "source", output[:2]},
		{"reordered calls", "source", []openai.ResponsesOutputItem{text, second, first}},
		{"different call ID", "source", []openai.ResponsesOutputItem{text, newID, second}},
		{"different name", "source", []openai.ResponsesOutputItem{text, newName, second}},
		{"different arguments", "source", []openai.ResponsesOutputItem{text, first, newArgs}},
		{"different namespace", "source", []openai.ResponsesOutputItem{text, newNamespace, second}},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				_, wire := probe.post(
					t,
					tc.thread,
					replayWithResults(t, tc.items),
					`{"text":"done"}`,
				)
				if len(wire.calls) != len(tc.items)-1 {
					t.Fatal("the upstream fixture did not receive the supplied tool calls")
				}

				for _, call := range wire.calls {
					if call.signature != "" &&
						call.signature != "skip_thought_signature_validator" {
						t.Fatalf("an unmatched reply reused a stored signature: %q", call.signature)
					}
				}
			},
		)
	}
}

func TestResponsesRejectsForeignAndAmbiguousSignatures(t *testing.T) {
	probe := responsesReplayProbe{store: testReplyStore(t), listener: "openai", stream: false}
	output, _ := probe.post(
		t,
		"",
		"",
		`{"functionCall":{"name":"check","args":{"k":1}},"thoughtSignature":"signature-one"}`,
	)
	if len(output) != 1 || output[0].Type != "function_call" {
		t.Fatal("expected one public tool call")
	}

	var call openai.ToolCall
	call.ID = output[0].CallID
	call.Function.Name = output[0].Name
	call.Function.Arguments = output[0].Arguments
	digest := responsesToolDigest([]openai.ToolCall{call})
	record, found, err := probe.store.FindToolReply(t.Context(), "", digest)
	if err != nil || !found {
		t.Fatalf("read original signed reply: found=%t, err=%v", found, err)
	}

	history := replayWithResults(t, output)
	check := func(t *testing.T, store replay.Store, other replay.Record) {
		t.Helper()
		if err := store.Save(t.Context(), other); err != nil {
			t.Fatal(err)
		}

		client := probe
		client.store = store
		_, wire := client.post(t, "", history, `{"text":"done"}`)
		if len(wire.calls) != 1 ||
			wire.calls[0].signature != "skip_thought_signature_validator" {
			t.Fatalf(
				"expected validator-bypass sentinel on unmatched tool call, got %+v",
				wire.calls,
			)
		}
	}

	t.Run(
		"different provider",
		func(t *testing.T) {
			foreign := record
			foreign.Provider = "codex"
			check(t, testReplyStore(t), foreign)
		},
	)
	t.Run(
		"ambiguous reply",
		func(t *testing.T) {
			duplicate := record
			duplicate.Reference.ReplyID = replay.NewID()
			check(t, probe.store, duplicate)
		},
	)
}

func TestResponsesCannotCompleteSignedCallWithoutStorage(t *testing.T) {
	var probe responsesReplayProbe
	probe.listener = "openai"
	probe.stream = true
	rec, _ := probe.exchange(t, "source", "", lookupParts(""))
	frames := parseResponsesStreamFrames(t, rec.Body.String())
	if len(frames) == 0 || frames[len(frames)-1].Name != "response.failed" {
		t.Fatal("expected the stream to report the signature storage failure")
	}
}

func lookupParts(secondSignature string) string {
	optional := ""
	if secondSignature != "" {
		optional = fmt.Sprintf(`,"thoughtSignature":%q`, secondSignature)
	}

	name := openai.ProjectFunctionName("files", "lookup")

	return `{"text":"checking"},` +
		`{"functionCall":{"id":"native-first","name":"` + name +
		`","args":{"k":1}},"thoughtSignature":"signature-one"},` +
		`{"functionCall":{"id":"native-second","name":"check","args":{"k":2}}` + optional + `}`
}

func replayWithResults(t *testing.T, output []openai.ResponsesOutputItem) string {
	t.Helper()
	var history strings.Builder

	for _, item := range output {
		wire, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}

		history.WriteByte(',')
		history.Write(wire)
	}

	for _, item := range output {
		switch item.Type {
		case "function_call":
			fmt.Fprintf(
				&history,
				`,{"type":"function_call_output","call_id":%q,"output":"ok"}`,
				item.CallID,
			)
		case openai.ResponsesInputTypeCustomToolCall:
			fmt.Fprintf(
				&history,
				`,{"type":"custom_tool_call_output","call_id":%q,"output":"Success."}`,
				item.CallID,
			)
		case openai.ResponsesInputTypeToolSearchCall:
			fmt.Fprintf(
				&history,
				`,{"type":"tool_search_output","call_id":%q,"status":"completed","execution":"client","tools":[]}`,
				item.CallID,
			)
		}
	}

	return history.String()
}

type responsesReplayProbe struct {
	store    replay.Store
	listener string
	stream   bool
}

type signedReplayCall struct {
	id, signature string
}

type replayObservation struct {
	session string
	calls   []signedReplayCall
}

// Recreate the adapter on each request. Only the on-disk reply store survives.
func (p responsesReplayProbe) exchange(
	t *testing.T,
	thread string,
	history string,
	parts string,
) (*httptest.ResponseRecorder, replayObservation) {
	t.Helper()
	requests := make(chan replayObservation, 1)
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests <- observeReplay(t, r.Body)
			_, _ = io.WriteString(
				w,
				"data: "+
					`{"response":{"candidates":[{"content":{"parts":[`+parts+
					`]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4,"thoughtsTokenCount":0}}}`+"\n\n",
			)
		}),
	)
	srv.deps.ReplyStore = p.store
	payload := fmt.Sprintf(
		`{"model":"gemini-fixture","stream":%t,
		"tools":[{"type":"namespace","name":"files","tools":[{"type":"function","name":"lookup"}]},
			{"type":"function","name":"check"},
			{"type":"custom","name":"apply_patch","description":"Edit files"},
			{"type":"tool_search","execution":"client","description":"Search tools"}],
		"input":[{"role":"user","content":"check"}%s]}`,
		p.stream,
		history,
	)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	if thread != "" {
		req.Header.Set("Thread-Id", thread)
	}

	req = req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, p.listener))
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)

	select {
	case wire := <-requests:
		return rec, wire
	default:
		t.Fatalf("missing upstream request (status=%d body=%s)", rec.Code, rec.Body.String())

		return nil, replayObservation{}
	}
}

func (p responsesReplayProbe) post(
	t *testing.T,
	thread string,
	history string,
	parts string,
) ([]openai.ResponsesOutputItem, replayObservation) {
	t.Helper()
	rec, wire := p.exchange(t, thread, history, parts)
	if rec.Code != http.StatusOK {
		t.Fatalf("Responses status %d: %s", rec.Code, rec.Body)
	}

	for _, private := range []string{"native-first", "native-second", "signature-", "clyde-replay"} {
		if bytes.Contains(rec.Body.Bytes(), []byte(private)) {
			t.Fatal("Responses exposed private replay data")
		}
	}

	var result openai.ResponsesResponse
	if p.stream {
		frames := parseResponsesStreamFrames(t, rec.Body.String())
		last := frames[len(frames)-1]
		if last.Name != "response.completed" || last.Response == nil {
			t.Fatal("expected a completed response")
		}

		result = *last.Response
	} else if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}

	return result.Output, wire
}

func observeReplay(t *testing.T, reader io.Reader) replayObservation {
	t.Helper()
	var body struct {
		Request struct {
			SessionID string `json:"sessionId"`
			Contents  []struct {
				Parts []struct {
					Call *struct {
						ID string `json:"id"`
					} `json:"functionCall"`
					Signature string `json:"thoughtSignature"`
				} `json:"parts"`
			} `json:"contents"`
		} `json:"request"`
	}
	if err := json.NewDecoder(reader).Decode(&body); err != nil {
		t.Error(err)
	}

	wire := replayObservation{session: body.Request.SessionID}
	for _, content := range body.Request.Contents {
		for _, part := range content.Parts {
			if part.Call != nil {
				wire.calls = append(wire.calls, signedReplayCall{part.Call.ID, part.Signature})
			}
		}
	}

	return wire
}

func TestResponsesForwardsReasoningAdditionalToolsAndFlattenedToolChoice(t *testing.T) {
	t.Parallel()

	requests := make(chan string, 1)
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read upstream body: %v", err)
			}

			requests <- string(raw)

			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(
				w,
				"data: "+
					`{"response":{"candidates":[{"content":{"parts":[{"text":"done"}]},"finishReason":"STOP"}],`+
					`"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4}}}`+"\n\n",
			)
		}),
	)

	payload := `{
		"model":"gemini-fixture",
		"stream":false,
		"tools":[{"type":"custom","name":"apply_patch","description":"Edit files"}],
		"tool_choice":{"type":"custom","name":"apply_patch"},
		"input":[
			{"role":"user","content":"start"},
			{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"extra_tool","parameters":{"type":"object"}}]},
			{"type":"reasoning","summary":[{"type":"summary_text","text":"Check git status first."}]},
			{"type":"custom_tool_call","call_id":"call_1","name":"apply_patch","input":"*** Begin Patch\n*** End Patch"},
			{"type":"custom_tool_call_output","call_id":"call_1","output":"ok"}
		]
	}`

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, "openai"))
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	raw := <-requests
	var body struct {
		Request struct {
			SystemInstruction *struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"systemInstruction"`
			Contents []struct {
				Role  string `json:"role"`
				Parts []struct {
					Text         string `json:"text"`
					FunctionCall *struct {
						Name string `json:"name"`
					} `json:"functionCall"`
					Signature string `json:"thoughtSignature"`
				} `json:"parts"`
			} `json:"contents"`
			Tools []struct {
				Declarations []struct {
					Name string `json:"name"`
				} `json:"functionDeclarations"`
			} `json:"tools"`
			ToolConfig *struct {
				Calling struct {
					Mode  string   `json:"mode"`
					Names []string `json:"allowedFunctionNames"`
				} `json:"functionCallingConfig"`
			} `json:"toolConfig"`
		} `json:"request"`
	}
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("decode upstream request: %v", err)
	}

	if body.Request.SystemInstruction != nil {
		t.Fatalf(
			"unexpected systemInstruction from additional_tools: %+v",
			body.Request.SystemInstruction,
		)
	}

	if len(body.Request.Contents) != 4 {
		t.Fatalf("contents len = %d, want 4: %s", len(body.Request.Contents), raw)
	}

	if body.Request.Contents[1].Role != "model" ||
		len(body.Request.Contents[1].Parts) != 1 ||
		body.Request.Contents[1].Parts[0].Text != "Check git status first." {
		t.Fatalf("reasoning content = %+v, want model text part", body.Request.Contents[1])
	}

	if body.Request.Contents[2].Parts[0].Signature != "skip_thought_signature_validator" {
		t.Fatalf(
			"tool call signature = %q, want skip_thought_signature_validator",
			body.Request.Contents[2].Parts[0].Signature,
		)
	}

	foundExtra := false

	for _, group := range body.Request.Tools {
		for _, decl := range group.Declarations {
			if decl.Name == "extra_tool" {
				foundExtra = true
			}
		}
	}

	if !foundExtra {
		t.Fatalf("extra_tool from additional_tools missing in upstream tools: %s", raw)
	}

	if body.Request.ToolConfig == nil ||
		body.Request.ToolConfig.Calling.Mode != "ANY" ||
		len(body.Request.ToolConfig.Calling.Names) != 1 ||
		body.Request.ToolConfig.Calling.Names[0] != "apply_patch" {
		t.Fatalf("toolConfig = %+v, want ANY [apply_patch]", body.Request.ToolConfig)
	}
}
