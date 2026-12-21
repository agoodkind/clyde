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
					if call.signature != "" {
						t.Fatal("an unmatched reply reused a stored signature")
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
		if len(wire.calls) != 1 || wire.calls[0].signature != "" {
			t.Fatal("expected one unsigned tool call")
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
		if item.Type == "function_call" {
			fmt.Fprintf(
				&history,
				`,{"type":"function_call_output","call_id":%q,"output":"ok"}`,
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
			{"type":"function","name":"check"}],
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
		t.Fatal("missing upstream request")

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
