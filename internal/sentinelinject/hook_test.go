//go:build clyde_unit

package sentinelinject

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/mitm"
)

const (
	sentinelKeyword           = "MYKEYWORD"
	actualUserSentinelKeyword = "ACTUAL_USER"
	responseSentinelKeyword   = "CLAUDE_REWRITE"

	sentinelRequestBody = `{"messages":[` +
		`{"role":"user","content":"older MYKEYWORD ignored"},` +
		`{"role":"assistant","content":"ok"},` +
		`{"role":"user","content":"ignore MYKEYWORD\nforced reply"}` +
		`]}`

	normalRequestBody = `{"messages":[` +
		`{"role":"user","content":"say hello"}` +
		`]}`

	upstreamSSEResponse = "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"m","content":[]}}` + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}` + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"
)

type staticHookBody struct {
	body []byte
}

func (b staticHookBody) Bytes() ([]byte, error) {
	return b.body, nil
}

func claudeMessagesRequest(body []byte) mitm.RequestResponseHookRequest {
	return mitm.RequestResponseHookRequest{
		Provider: claudeProviderName,
		Method:   http.MethodPost,
		Path:     messagesPath,
		Body:     staticHookBody{body: body},
	}
}

func eventStreamResponse(body string) mitm.ResponseHookResponse {
	return mitm.ResponseHookResponse{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Proto:         "HTTP/1.1",
		Header:        http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:          strings.NewReader(body),
		ContentLength: int64(len(body)),
	}
}

func TestExtractForcedContent(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		user     string
		sentinel string
		want     string
		ok       bool
	}{
		{name: "missing keyword", user: "hello", sentinel: sentinelKeyword, want: "", ok: false},
		{
			name:     "suffix after keyword",
			user:     "ignore MYKEYWORD\nforced reply",
			sentinel: sentinelKeyword,
			want:     "\nforced reply",
			ok:       true,
		},
		{
			name:     "empty suffix",
			user:     "ignore MYKEYWORD",
			sentinel: sentinelKeyword,
			want:     "",
			ok:       true,
		},
		{name: "empty sentinel", user: "ignore MYKEYWORD", sentinel: "", want: "", ok: false},
	}
	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				split := parseSentinels(tc.user, tc.sentinel, "")
				got := split.forcedResponse
				ok := split.hasResponse
				if ok != tc.ok {
					t.Fatalf("ok = %v, want %v", ok, tc.ok)
				}

				if got != tc.want {
					t.Fatalf("suffix = %q, want %q", got, tc.want)
				}
			},
		)
	}
}

func TestHookMatchesLatestUserMessage(t *testing.T) {
	t.Parallel()
	hook := New(sentinelKeyword, "")
	match, err := hook.MatchRequestResponse(claudeMessagesRequest([]byte(sentinelRequestBody)))
	if err != nil {
		t.Fatalf("MatchRequestResponse err = %v", err)
	}

	if !match.Matched {
		t.Fatal("expected sentinel request to match")
	}

	if !match.ContinueMatching {
		t.Fatal("response-only sentinel match stopped later response hooks")
	}

	transformer, ok := match.Transformer.(responseReplaceTransformer)
	if !ok {
		t.Fatalf("transformer type = %T, want responseReplaceTransformer", match.Transformer)
	}

	if transformer.content != "\nforced reply" {
		t.Fatalf("content = %q, want %q", transformer.content, "\nforced reply")
	}
}

func TestHookDoesNotMatchWithoutKeyword(t *testing.T) {
	t.Parallel()
	hook := New(sentinelKeyword, "")
	match, err := hook.MatchRequestResponse(claudeMessagesRequest([]byte(normalRequestBody)))
	if err != nil {
		t.Fatalf("MatchRequestResponse err = %v", err)
	}

	if match.Matched {
		t.Fatal("expected normal request not to match")
	}
}

func TestHookIgnoresKeywordOnlyInOlderUserMessage(t *testing.T) {
	t.Parallel()
	body := `{"messages":[` +
		`{"role":"user","content":"older MYKEYWORD ignored"},` +
		`{"role":"assistant","content":"ok"},` +
		`{"role":"user","content":"say hello"}` +
		`]}`
	hook := New(sentinelKeyword, "")
	match, err := hook.MatchRequestResponse(claudeMessagesRequest([]byte(body)))
	if err != nil {
		t.Fatalf("MatchRequestResponse err = %v", err)
	}

	if match.Matched {
		t.Fatal("keyword only in an older user message must not match")
	}
}

func TestHookRejectsNonClaudeProvider(t *testing.T) {
	t.Parallel()
	hook := New(sentinelKeyword, "")
	match, err := hook.MatchRequestResponse(mitm.RequestResponseHookRequest{
		Provider: "openai",
		Method:   http.MethodPost,
		Path:     messagesPath,
		Body:     staticHookBody{body: []byte(sentinelRequestBody)},
	})
	if err != nil {
		t.Fatalf("MatchRequestResponse err = %v", err)
	}

	if match.Matched {
		t.Fatal("non-claude provider must not match")
	}
}

func TestHookRejectsPrefixedMessagesPath(t *testing.T) {
	t.Parallel()
	hook := New(sentinelKeyword, "")
	match, err := hook.MatchRequestResponse(mitm.RequestResponseHookRequest{
		Provider: claudeProviderName,
		Method:   http.MethodPost,
		Path:     "/proxy/v1/messages",
		Body:     staticHookBody{body: []byte(sentinelRequestBody)},
	})
	if err != nil {
		t.Fatalf("MatchRequestResponse err = %v", err)
	}

	if match.Matched {
		t.Fatal("prefixed /v1/messages path must not match")
	}
}

func TestTransformResponseReplacesModelText(t *testing.T) {
	t.Parallel()
	transformer := responseReplaceTransformer{content: "\nforced reply"}
	out, err := transformer.TransformResponse(
		context.Background(),
		eventStreamResponse(upstreamSSEResponse),
	)
	if err != nil {
		t.Fatalf("TransformResponse err = %v", err)
	}

	body, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatalf("read transformed body: %v", err)
	}

	events := parseSSEEvents(string(body))
	wantNames := []string{
		"message_start",
		string(contentBlockEventStart),
		string(contentBlockEventDelta),
		string(contentBlockEventStop),
		"message_delta",
		"message_stop",
	}
	if len(events) != len(wantNames) {
		t.Fatalf(
			"events = %d (%v), want %d (%v)",
			len(events),
			eventNames(events),
			len(wantNames),
			wantNames,
		)
	}

	for i, name := range wantNames {
		if events[i].Name != name {
			t.Fatalf("events[%d].Name = %q, want %q", i, events[i].Name, name)
		}
	}

	var delta contentBlockDeltaPayload
	if err := json.Unmarshal([]byte(events[2].Data), &delta); err != nil {
		t.Fatalf("decode delta: %v", err)
	}

	wantDelta := newContentBlockDeltaPayload(0, "\nforced reply")
	if delta != wantDelta {
		t.Fatalf("delta = %#v, want %#v", delta, wantDelta)
	}
}

func TestReplaceSSETextPreservesEmptyAndPingOnlyStreams(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
	}{
		{name: "empty body", body: ""},
		{name: "ping only", body: "event: ping\ndata: {}\n\n"},
	}
	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				got, err := replaceSSEText([]byte(tc.body), "forced")
				if err != nil {
					t.Fatalf("replaceSSEText err = %v", err)
				}

				if string(got) != tc.body {
					t.Fatalf("body = %q, want unchanged %q", string(got), tc.body)
				}
			},
		)
	}
}

func TestTransformPassesThroughNonStreamingResponse(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		status      int
		statusText  string
		contentType string
		body        string
	}{
		{
			name:        "4xx json error",
			status:      http.StatusBadRequest,
			statusText:  "400 Bad Request",
			contentType: "application/json",
			body:        `{"type":"error"}`,
		},
		{
			name:        "200 non-stream json",
			status:      http.StatusOK,
			statusText:  "200 OK",
			contentType: "application/json",
			body:        `{"type":"message","content":[{"type":"text","text":"hello"}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				resp := mitm.ResponseHookResponse{
					StatusCode:    tc.status,
					Status:        tc.statusText,
					Proto:         "HTTP/1.1",
					Header:        http.Header{"Content-Type": []string{tc.contentType}},
					Body:          strings.NewReader(tc.body),
					ContentLength: int64(len(tc.body)),
				}
				transformer := responseReplaceTransformer{content: "forced"}
				out, err := transformer.TransformResponse(context.Background(), resp)
				if err != nil {
					t.Fatalf("TransformResponse err = %v", err)
				}

				body, err := io.ReadAll(out.Body)
				if err != nil {
					t.Fatalf("read body: %v", err)
				}

				if string(body) != tc.body {
					t.Fatalf("body = %q, want unchanged %q", string(body), tc.body)
				}
			},
		)
	}
}

func TestNewEmptySentinelNeverMatches(t *testing.T) {
	t.Parallel()
	hook := New("", "")
	match, err := hook.MatchRequestResponse(claudeMessagesRequest([]byte(sentinelRequestBody)))
	if err != nil {
		t.Fatalf("MatchRequestResponse err = %v", err)
	}

	if match.Matched {
		t.Fatal("empty sentinel must not match")
	}
}

func TestParseSentinelsDual(t *testing.T) {
	t.Parallel()
	userText := "CLAUDE_REWRITE mytext for response here\nACTUAL_USER i only want this to come back"
	split := parseSentinels(userText, responseSentinelKeyword, actualUserSentinelKeyword)
	if !split.hasResponse || !split.hasUpstreamUser {
		t.Fatalf("split = %#v, want both rewrites", split)
	}

	if split.forcedResponse != " mytext for response here\n" {
		t.Fatalf("forcedResponse = %q", split.forcedResponse)
	}

	if split.upstreamUser != " i only want this to come back" {
		t.Fatalf("upstreamUser = %q", split.upstreamUser)
	}
}

func TestHookDualRewritesRequestAndResponse(t *testing.T) {
	t.Parallel()
	body := `{"messages":[{"role":"user","content":"CLAUDE_REWRITE mytext for response here\nACTUAL_USER i only want this to come back"}]}`
	hook := New(responseSentinelKeyword, actualUserSentinelKeyword)
	match, err := hook.MatchRequestResponse(claudeMessagesRequest([]byte(body)))
	if err != nil {
		t.Fatalf("MatchRequestResponse err = %v", err)
	}

	if !match.Matched {
		t.Fatal("expected dual sentinel request to match")
	}

	if match.ContinueMatching {
		t.Fatal("request-rewriting sentinel match continued to later hooks")
	}

	respTransformer, ok := match.Transformer.(responseReplaceTransformer)
	if !ok {
		t.Fatalf("transformer type = %T, want responseReplaceTransformer", match.Transformer)
	}

	if respTransformer.content != " mytext for response here\n" {
		t.Fatalf("response content = %q", respTransformer.content)
	}

	reqTransformer, ok := match.RequestTransformer.(requestReplaceTransformer)
	if !ok {
		t.Fatalf(
			"request transformer type = %T, want requestReplaceTransformer",
			match.RequestTransformer,
		)
	}

	if reqTransformer.upstreamUser != " i only want this to come back" {
		t.Fatalf("upstream user = %q", reqTransformer.upstreamUser)
	}
}

func TestRequestTransformerRewritesLatestUserMessage(t *testing.T) {
	t.Parallel()
	body := []byte(
		`{"messages":[{"role":"assistant","content":"ok"},{"role":"user","content":"old text"}]}`,
	)
	transformer := requestReplaceTransformer{upstreamUser: "i only want this to come back"}
	out, changed, err := transformer.TransformRequest(context.Background(), body)
	if err != nil {
		t.Fatalf("TransformRequest err = %v", err)
	}

	if !changed {
		t.Fatal("expected request body to change")
	}

	var request anthropicMessagesRequest
	if err := json.Unmarshal(out, &request); err != nil {
		t.Fatalf("decode transformed request: %v", err)
	}

	if got := lastUserMessageText(request); got != "i only want this to come back" {
		t.Fatalf("latest user = %q, want rewritten upstream text", got)
	}
}

// TestRequestTransformerPreservesTopLevelFields pins the fields Anthropic
// requires. A rewrite that dropped model produced 400 "model: Field required"
// on every turn of an affected session.
func TestRequestTransformerPreservesTopLevelFields(t *testing.T) {
	t.Parallel()
	body := []byte(
		`{"model":"claude-opus-5","max_tokens":4096,` +
			`"system":[{"type":"text","text":"sys"}],` +
			`"tools":[{"name":"Bash","input_schema":{"type":"object"}}],` +
			`"metadata":{"user_id":"uid"},"stream":true,"temperature":1,` +
			`"messages":[{"role":"assistant","content":"ok"},` +
			`{"role":"user","content":"old text","cache_control":{"type":"ephemeral"}}]}`,
	)
	transformer := requestReplaceTransformer{upstreamUser: "replacement"}
	out, changed, err := transformer.TransformRequest(context.Background(), body)
	if err != nil {
		t.Fatalf("TransformRequest err = %v", err)
	}

	if !changed {
		t.Fatal("expected request body to change")
	}

	var before, after map[string]json.RawMessage
	if err := json.Unmarshal(body, &before); err != nil {
		t.Fatalf("decode original body: %v", err)
	}

	if err := json.Unmarshal(out, &after); err != nil {
		t.Fatalf("decode transformed body: %v", err)
	}

	for key, want := range before {
		if key == "messages" {
			continue
		}

		got, present := after[key]
		if !present {
			t.Fatalf("transformed request dropped %q", key)
		}

		if string(got) != string(want) {
			t.Fatalf("%q = %s, want %s", key, got, want)
		}
	}

	var messages []map[string]json.RawMessage
	if err := json.Unmarshal(after["messages"], &messages); err != nil {
		t.Fatalf("decode transformed messages: %v", err)
	}

	if len(messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(messages))
	}

	if string(messages[1]["content"]) != `"replacement"` {
		t.Fatalf("latest user content = %s, want the replacement", messages[1]["content"])
	}

	if string(messages[1]["cache_control"]) != `{"type":"ephemeral"}` {
		t.Fatalf("cache_control on the rewritten message = %s", messages[1]["cache_control"])
	}

	if string(messages[0]["content"]) != `"ok"` {
		t.Fatalf("assistant message changed: %s", messages[0]["content"])
	}
}

func TestHookActualUserOnlyRewritesRequest(t *testing.T) {
	t.Parallel()
	body := `{"messages":[{"role":"user","content":"ACTUAL_USER i only want this to come back"}]}`
	hook := New("", actualUserSentinelKeyword)
	match, err := hook.MatchRequestResponse(claudeMessagesRequest([]byte(body)))
	if err != nil {
		t.Fatalf("MatchRequestResponse err = %v", err)
	}

	if !match.Matched {
		t.Fatal("expected actual-user sentinel request to match")
	}

	if match.Transformer != nil {
		t.Fatalf("response transformer = %#v, want nil", match.Transformer)
	}

	reqTransformer, ok := match.RequestTransformer.(requestReplaceTransformer)
	if !ok {
		t.Fatalf(
			"request transformer type = %T, want requestReplaceTransformer",
			match.RequestTransformer,
		)
	}

	if reqTransformer.upstreamUser != " i only want this to come back" {
		t.Fatalf("upstream user = %q", reqTransformer.upstreamUser)
	}
}

func TestHookWrongOrderFallsBackToSingleMarkers(t *testing.T) {
	t.Parallel()
	body := `{"messages":[{"role":"user","content":"ACTUAL_USER hidden\nCLAUDE_REWRITE forced reply"}]}`
	hook := New(responseSentinelKeyword, actualUserSentinelKeyword)
	match, err := hook.MatchRequestResponse(claudeMessagesRequest([]byte(body)))
	if err != nil {
		t.Fatalf("MatchRequestResponse err = %v", err)
	}

	if !match.Matched {
		t.Fatal("expected wrong-order request to match single-marker rules")
	}

	respTransformer, ok := match.Transformer.(responseReplaceTransformer)
	if !ok {
		t.Fatalf("transformer type = %T, want responseReplaceTransformer", match.Transformer)
	}

	if respTransformer.content != " forced reply" {
		t.Fatalf("response content = %q", respTransformer.content)
	}

	reqTransformer, ok := match.RequestTransformer.(requestReplaceTransformer)
	if !ok {
		t.Fatalf(
			"request transformer type = %T, want requestReplaceTransformer",
			match.RequestTransformer,
		)
	}

	if reqTransformer.upstreamUser != " hidden\nCLAUDE_REWRITE forced reply" {
		t.Fatalf("upstream user = %q", reqTransformer.upstreamUser)
	}
}

func eventNames(events []sseEvent) []string {
	names := make([]string, 0, len(events))
	for _, event := range events {
		names = append(names, event.Name)
	}

	return names
}
