package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

type antigravityFixtureAuth struct{}

func (antigravityFixtureAuth) Token(context.Context) (string, error) {
	return "fixture-antigravity-token", nil
}

func newAntigravityTestUpstream(t *testing.T, generation http.Handler) *httptest.Server {
	t.Helper()

	return newLoopbackHTTPServer(t, antigravityTestUpstreamHandler(generation))
}

func antigravityTestUpstreamHandler(generation http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(
		"POST /v1internal:listExperiments",
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(
				w,
				`{"flags":[{"name":"enable-prompt-cache-keep-alive","boolValue":false}]}`,
			)
		},
	)
	mux.HandleFunc(
		"POST /v1internal:fetchAvailableModels",
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(
				w,
				`{"models":{
			"gemini-fixture":{"model":"MODEL_FIXTURE"},
			"gemini-2.5-pro":{"model":"MODEL_GEMINI_2_5_PRO"},
			"gemini-2.5-flash":{"model":"MODEL_GEMINI_2_5_FLASH"}
		}}`,
			)
		},
	)
	mux.Handle("POST /v1internal:streamGenerateContent", generation)

	return mux
}

func newAntigravityRoutingServer(t *testing.T, upstream http.Handler) *Server {
	t.Helper()
	wire := newAntigravityTestUpstream(t, upstream)

	return newAntigravityRoutingServerAt(t, wire.URL)
}

func newAntigravityRoutingServerAt(t *testing.T, baseURL string) *Server {
	t.Helper()

	cfg := antigravityRoutingTestConfig(baseURL)
	srv, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{
			GetAuth: func(id adapterresolver.ProviderID) adapterprovider.AuthLookup {
				if id == adapterresolver.ProviderAntigravity {
					return antigravityFixtureAuth{}
				}

				return nil
			},
			ReplyStore: testReplyStore(t),
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatal(err)
	}

	return srv
}

func antigravityRoutingTestConfig(upstreamURL string) config.AdapterConfig {
	cfg := baseConfig()
	cfg.Antigravity = config.AdapterAntigravity{
		Enabled:       true,
		BaseURL:       upstreamURL,
		ClientVersion: "1.2.3",
		ClientID:      "fixture-client",
		ClientSecret:  "fixture-secret",
		Project:       "fixture-project",
	}
	cfg.ModelRoutes = append(
		cfg.ModelRoutes,
		modelRouteForTest(
			"gemini-*",
			config.AdapterModelProviderAntigravity,
			config.AdapterIngressOpenAI,
			config.AdapterIngressCursor,
		),
	)

	return cfg
}

func TestAntigravityGenericChatRestoresScopedToolSignature(t *testing.T) {
	const signature = "fixture-thought-signature"
	requests := make(chan string, 3)
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read upstream request: %v", err)
			}

			requests <- string(body)
			_, _ = io.WriteString(
				w,
				"data: "+
					`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"fixture-call","name":"lookup","args":{"key":1}},"thoughtSignature":"`+
					signature+`"}]},"finishReason":"STOP"}]}}`+"\n\n",
			)
		}),
	)

	post := func(body []byte) ChatResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, "openai"))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)

		var completion ChatResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &completion); err != nil ||
			rec.Code != http.StatusOK || len(completion.Choices) != 1 {
			t.Fatalf("status = %d, body = %s, decode error = %v", rec.Code, rec.Body.String(), err)
		}

		return completion
	}

	first := post(
		[]byte(`{"model":"gemini-fixture","messages":[{"role":"user","content":"hello"}]}`),
	)
	firstWire := <-requests
	echo := first.Choices[0].Message
	if len(echo.ToolCalls) != 1 || !strings.Contains(string(echo.Content), "clyde-replay") {
		t.Fatalf("reply is missing the tool call or replay reference: %+v", echo)
	}

	var request ChatRequest
	request.Model = "gemini-fixture"
	request.Messages = []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"hello"`)},
		echo,
		{Role: "tool", ToolCallID: "fixture-call", Content: json.RawMessage(`"tool result"`)},
	}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}

	post(body)
	secondWire := <-requests
	if !strings.Contains(secondWire, `"thoughtSignature":"`+signature+`"`) ||
		strings.Contains(secondWire, "clyde-replay") {
		t.Fatalf(
			"upstream did not receive the stored signature without the replay marker: %s",
			secondWire,
		)
	}

	var firstSession, secondSession struct {
		Request struct {
			SessionID string `json:"sessionId"`
		} `json:"request"`
	}
	if err := json.Unmarshal([]byte(firstWire), &firstSession); err != nil {
		t.Fatal(err)
	}

	if err := json.Unmarshal([]byte(secondWire), &secondSession); err != nil {
		t.Fatal(err)
	}

	if firstSession.Request.SessionID == "" ||
		secondSession.Request.SessionID != firstSession.Request.SessionID {
		t.Fatalf(
			"session IDs = %q and %q",
			firstSession.Request.SessionID,
			secondSession.Request.SessionID,
		)
	}

	request.Messages[1].ToolCalls[0].Function.Arguments = `{"key":2}`
	body, err = json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}

	post(body)
	if wire := <-requests; strings.Contains(wire, `"thoughtSignature":"`+signature+`"`) {
		t.Fatal("adapter restored a signature after the tool call changed")
	}
}

func TestAntigravityQuotaExhaustion(t *testing.T) {
	const failure = `{"error":{"code":429,"message":"Individual quota reached.","status":"RESOURCE_EXHAUSTED","details":[
		{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED",
		 "metadata":{"quotaResetTimeStamp":"2026-12-25T05:05:15Z"}},
		{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"197844.787167011s"}]}}`
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, failure)
		}),
	)

	const request = `{"model":"gemini-fixture","input":"hello","stream":true}`
	status, response := serveOpenAIJSON(t, srv, "/v1/responses", "openai", request)
	got := response.Error
	if status != http.StatusTooManyRequests || got.Type != "usage_limit_reached" ||
		got.Code != "insufficient_quota" || got.Message != "Individual quota reached." ||
		got.ResetsAt == nil || *got.ResetsAt != 1798175115 || got.Clyde == nil ||
		got.Clyde.RequestID == "" {
		t.Fatalf("Responses status = %d, error = %+v", status, got)
	}

	status, response = serveOpenAIJSON(t, srv, "/v1/responses", "cursor", request)
	if status != http.StatusBadRequest || response.Error.Type != "invalid_request_error" ||
		response.Error.Code != "upstream_rate_limited" || response.Error.ResetsAt != nil {
		t.Fatalf("Cursor status = %d, error = %+v", status, response.Error)
	}

	status, response = serveOpenAIJSON(
		t,
		srv,
		"/v1/chat/completions",
		"openai",
		`{"model":"gemini-fixture","messages":[{"role":"user","content":"hello"}]}`,
	)
	if status != http.StatusTooManyRequests || response.Error.Type != "rate_limit_error" ||
		response.Error.Code != "upstream_rate_limited" || response.Error.ResetsAt != nil {
		t.Fatalf("Chat Completions status = %d, error = %+v", status, response.Error)
	}
}

func TestAntigravityContextLengthExceededByListener(t *testing.T) {
	const providerMessage = "The input token count exceeds the maximum number of tokens allowed (1048576)."
	const failure = `{"error":{"code":400,"message":"` + providerMessage + `","status":"INVALID_ARGUMENT"}}`
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, failure)
		}),
	)

	for _, tc := range []struct {
		path string
		body string
	}{
		{path: "/v1/responses", body: `{"model":"gemini-fixture","input":"hello","stream":true}`},
		{
			path: "/v1/chat/completions",
			body: `{"model":"gemini-fixture","messages":[{"role":"user","content":"hello"}]}`,
		},
	} {
		for _, listener := range []string{"openai", "cursor"} {
			status, response := serveOpenAIJSON(t, srv, tc.path, listener, tc.body)
			got := response.Error
			if status != http.StatusBadRequest || got.Type != "invalid_request_error" ||
				got.Code != "context_length_exceeded" || got.Param != "messages" ||
				got.Message != providerMessage {
				t.Fatalf("%s/%s status = %d, error = %+v", tc.path, listener, status, got)
			}
		}
	}
}

func TestAntigravityResponsesWithoutResetTime(t *testing.T) {
	for _, test := range []struct {
		name, detail, wantType, wantCode string
	}{
		{"missing", `"reason":"QUOTA_EXHAUSTED"`, "usage_limit_reached", "insufficient_quota"},
		{
			"invalid",
			`"reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetTimeStamp":"bad"}`,
			"usage_limit_reached",
			"insufficient_quota",
		},
		{
			"capacity",
			`"reason":"MODEL_CAPACITY_EXHAUSTED"`,
			"rate_limit_error",
			"upstream_rate_limited",
		},
		{
			"throttled",
			`"reason":"RATE_LIMIT_EXCEEDED","metadata":{"quotaResetDelay":"30s"}`,
			"rate_limit_error",
			"upstream_rate_limited",
		},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				srv := newAntigravityRoutingServer(
					t,
					http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = io.WriteString(
							w,
							`{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo",`+test.detail+`}]}}`,
						)
					}),
				)
				status, response := serveOpenAIJSON(
					t,
					srv,
					"/v1/responses",
					"openai",
					`{"model":"gemini-fixture","input":"hello"}`,
				)
				if status != http.StatusTooManyRequests || response.Error.Type != test.wantType ||
					response.Error.Code != test.wantCode || response.Error.ResetsAt != nil {
					t.Fatalf("status = %d, error = %+v", status, response.Error)
				}
			},
		)
	}
}

func TestAntigravityRateLimitForwardsRetryAfterOnOpenAIListener(t *testing.T) {
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(
				w,
				`{"error":{"code":429,"message":"fixture rate limited","status":"RESOURCE_EXHAUSTED","details":[`+
					`{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`,
			)
		}),
	)

	tests := []struct {
		path, body string
	}{
		{
			path: "/v1/chat/completions",
			body: `{"model":"gemini-fixture","messages":[{"role":"user","content":"hello"}],"stream":true}`,
		},
		{path: "/v1/responses", body: `{"model":"gemini-fixture","input":"hello","stream":true}`},
	}
	for _, test := range tests {
		t.Run(
			test.path,
			func(t *testing.T) {
				openAIReq := httptest.NewRequest(
					http.MethodPost,
					test.path,
					strings.NewReader(test.body),
				)
				openAIReq.Header.Set("Content-Type", "application/json")
				openAIReq = openAIReq.WithContext(
					context.WithValue(openAIReq.Context(), ingressLabelKey{}, "openai"),
				)
				openAIRec := httptest.NewRecorder()
				srv.mux.ServeHTTP(openAIRec, openAIReq)
				if openAIRec.Code != http.StatusTooManyRequests ||
					openAIRec.Header().Get("Retry-After") != "30" {
					t.Fatalf(
						"OpenAI status = %d Retry-After = %q body = %s",
						openAIRec.Code,
						openAIRec.Header().Get("Retry-After"),
						openAIRec.Body.String(),
					)
				}

				cursorReq := httptest.NewRequest(
					http.MethodPost,
					test.path,
					strings.NewReader(test.body),
				)
				cursorReq.Header.Set("Content-Type", "application/json")
				cursorReq = cursorReq.WithContext(
					context.WithValue(cursorReq.Context(), ingressLabelKey{}, "cursor"),
				)
				cursorRec := httptest.NewRecorder()
				srv.mux.ServeHTTP(cursorRec, cursorReq)
				if cursorRec.Code != http.StatusBadRequest ||
					cursorRec.Header().Get("Retry-After") != "" {
					t.Fatalf(
						"Cursor status = %d Retry-After = %q body = %s",
						cursorRec.Code,
						cursorRec.Header().Get("Retry-After"),
						cursorRec.Body.String(),
					)
				}
			},
		)
	}
}

func TestAntigravityCursorChatRestoresScopedToolSignature(t *testing.T) {
	const signature = "cursor-fixture-thought-signature"
	requests := make(chan string, 3)
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read upstream request: %v", err)
			}

			requests <- string(body)
			_, _ = io.WriteString(
				w,
				"data: "+
					`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"fixture-call","name":"lookup","args":{"key":1}},"thoughtSignature":"`+
					signature+`"}]},"finishReason":"STOP"}]}}`+"\n\n",
			)
		}),
	)

	post := func(body []byte) ChatResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-cursor-conversation-id", "cursor-conv-1")
		req = req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, "cursor"))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)

		var completion ChatResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &completion); err != nil ||
			rec.Code != http.StatusOK || len(completion.Choices) != 1 {
			t.Fatalf("status = %d, body = %s, decode error = %v", rec.Code, rec.Body.String(), err)
		}

		return completion
	}

	first := post(
		[]byte(`{"model":"gemini-fixture","messages":[{"role":"user","content":"hello"}]}`),
	)
	firstWire := <-requests
	echo := first.Choices[0].Message
	if len(echo.ToolCalls) != 1 || !strings.Contains(string(echo.Content), "clyde-replay") {
		t.Fatalf("reply is missing the tool call or replay reference: %+v", echo)
	}

	var request ChatRequest
	request.Model = "gemini-fixture"
	request.Messages = []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"hello"`)},
		echo,
		{Role: "tool", ToolCallID: "fixture-call", Content: json.RawMessage(`"tool result"`)},
	}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}

	post(body)
	secondWire := <-requests
	if !strings.Contains(secondWire, `"thoughtSignature":"`+signature+`"`) ||
		strings.Contains(secondWire, "clyde-replay") {
		t.Fatalf(
			"upstream did not receive the stored signature without the replay marker: %s",
			secondWire,
		)
	}

	var firstSession, secondSession struct {
		Request struct {
			SessionID string `json:"sessionId"`
		} `json:"request"`
	}
	if err := json.Unmarshal([]byte(firstWire), &firstSession); err != nil {
		t.Fatal(err)
	}

	if err := json.Unmarshal([]byte(secondWire), &secondSession); err != nil {
		t.Fatal(err)
	}

	if firstSession.Request.SessionID != "cursor-conv-1" ||
		secondSession.Request.SessionID != firstSession.Request.SessionID {
		t.Fatalf(
			"session IDs = %q and %q, want cursor-conv-1",
			firstSession.Request.SessionID,
			secondSession.Request.SessionID,
		)
	}
}

func TestAntigravityCursorResponsesPreservesConversationIdentity(t *testing.T) {
	requests := make(chan string, 4)
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read upstream request: %v", err)
			}

			requests <- string(body)
			_, _ = io.WriteString(
				w,
				"data: "+
					`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}`+"\n\n",
			)
		}),
	)

	send := func(headerConvID string, body string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if headerConvID != "" {
			req.Header.Set("x-cursor-conversation-id", headerConvID)
		}

		req = req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, "cursor"))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}

		var wire struct {
			Request struct {
				SessionID string `json:"sessionId"`
			} `json:"request"`
		}
		if err := json.Unmarshal([]byte(<-requests), &wire); err != nil {
			t.Fatal(err)
		}

		return wire.Request.SessionID
	}

	turn1Header := send(
		"cursor-resp-conv-1",
		`{"model":"gemini-fixture","input":[{"role":"user","content":"turn one"}]}`,
	)
	turn2Header := send(
		"cursor-resp-conv-1",
		`{"model":"gemini-fixture","input":[{"role":"user","content":"turn one"},{"role":"assistant","content":"ok"},{"role":"user","content":"turn two"}]}`,
	)
	if turn1Header != "cursor-resp-conv-1" || turn2Header != "cursor-resp-conv-1" {
		t.Fatalf(
			"header session IDs = %q and %q, want cursor-resp-conv-1",
			turn1Header,
			turn2Header,
		)
	}

	turn1Prefix := send(
		"",
		`{"model":"gemini-fixture","input":[{"role":"user","content":"prefix turn one"}]}`,
	)
	turn2Prefix := send(
		"",
		`{"model":"gemini-fixture","input":[{"role":"user","content":"prefix turn one"},{"role":"assistant","content":"ok"},{"role":"user","content":"prefix turn two"}]}`,
	)
	if turn1Prefix == "" || turn1Prefix != turn2Prefix ||
		strings.HasPrefix(turn1Prefix, "responses:anonymous:") {
		t.Fatalf(
			"prefix session IDs = %q and %q, want one stable derived ID",
			turn1Prefix,
			turn2Prefix,
		)
	}
}

func TestAntigravityCompatRejectionAndWarningsByListener(t *testing.T) {
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(
				w,
				"data: "+
					`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}`+"\n\n",
			)
		}),
	)

	const body = `{"model":"gemini-fixture","input":"hello","store":true,"tools":[{"type":"file_search"}]}`

	openAIStatus, openAIErr := serveOpenAIJSON(t, srv, "/v1/responses", "openai", body)
	if openAIStatus != http.StatusBadRequest || openAIErr.Error.Param != "tools" {
		t.Fatalf("OpenAI status = %d, error = %+v, want 400 tools", openAIStatus, openAIErr.Error)
	}

	cursorReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	cursorReq.Header.Set("Content-Type", "application/json")
	cursorReq = cursorReq.WithContext(
		context.WithValue(cursorReq.Context(), ingressLabelKey{}, "cursor"),
	)
	cursorRec := httptest.NewRecorder()
	srv.mux.ServeHTTP(cursorRec, cursorReq)
	if cursorRec.Code != http.StatusOK {
		t.Fatalf("Cursor status = %d, body = %s", cursorRec.Code, cursorRec.Body.String())
	}

	warnings := strings.Join(cursorRec.Header().Values("X-Clyde-Warning"), "\n")
	if !strings.Contains(warnings, `"param":"store"`) ||
		!strings.Contains(warnings, "antigravity") ||
		!strings.Contains(warnings, `"code":"tool_unsupported"`) {
		t.Fatalf(
			"Cursor warnings = %q, want store antigravity warning and tool_unsupported",
			warnings,
		)
	}
}

func TestAntigravityResponsesWebSearchAndEncryptedReasoningRoundTrip(t *testing.T) {
	var upstreamBodies []string
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			upstreamBodies = append(upstreamBodies, string(raw))
			w.Header().Set("Content-Type", "text/event-stream")

			switch len(upstreamBodies) {
			case 1:
				// Turn 1 main call: model invokes synthetic search_web.
				_, _ = io.WriteString(
					w,
					"data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Checking web."},{"functionCall":{"id":"ws-call-1","name":"search_web","args":{"query":"clyde test"}},"thoughtSignature":"sig-tool-1"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"thoughtsTokenCount":2,"totalTokenCount":16}}}`+"\n\n",
				)
			case 2:
				// Turn 1 separated googleSearch-only subrequest.
				_, _ = io.WriteString(
					w,
					"data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Search result ok."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}}`+"\n\n",
				)
			case 3:
				// Turn 1 resumed main call with final answer + thoughtSignature.
				_, _ = io.WriteString(
					w,
					"data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Final grounded answer."},{"thoughtSignature":"sig-turn-1"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":15,"candidatesTokenCount":6,"totalTokenCount":21}}}`+"\n\n",
				)
			case 4:
				// Turn 2 with echoed encrypted_content.
				_, _ = io.WriteString(
					w,
					"data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Follow-up ok."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":3,"totalTokenCount":15}}}`+"\n\n",
				)
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		}),
	)

	const turn1Body = `{"model":"gemini-fixture","input":"Search for clyde test","store":false,"include":["reasoning.encrypted_content"],"tools":[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{}}},{"type":"web_search","external_web_access":true}]}`

	req1 := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(turn1Body))
	req1.Header.Set("Content-Type", "application/json")
	req1 = req1.WithContext(context.WithValue(req1.Context(), ingressLabelKey{}, "openai"))
	rec1 := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status = %d, body = %s", rec1.Code, rec1.Body.String())
	}

	var resp1 struct {
		Output []struct {
			Type             string `json:"type"`
			Status           string `json:"status"`
			EncryptedContent string `json:"encrypted_content"`
			Action           *struct {
				Type  string `json:"type"`
				Query string `json:"query"`
			} `json:"action"`
		} `json:"output"`
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("unmarshal turn 1 response: %v", err)
	}

	var gotEncrypted string
	var sawWebSearch bool

	for _, item := range resp1.Output {
		if item.Type == "reasoning" && item.EncryptedContent != "" {
			gotEncrypted = item.EncryptedContent
		}

		if item.Type == "web_search_call" && item.Action != nil &&
			item.Action.Type == "search" && item.Action.Query == "clyde test" {
			sawWebSearch = true
		}
	}

	if !sawWebSearch {
		t.Fatalf("turn 1 output missing web_search_call: %s", rec1.Body.String())
	}

	if gotEncrypted != "clyde:v1:antigravity:sig-turn-1" {
		t.Fatalf(
			"turn 1 encrypted_content = %q, want clyde:v1:antigravity:sig-turn-1",
			gotEncrypted,
		)
	}

	// Turn 2 echoes the encrypted_content back plus a foreign encrypted blob.
	turn2Body := `{"model":"gemini-fixture","store":false,"include":["reasoning.encrypted_content"],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Search for clyde test"}]},{"type":"reasoning","summary":[{"type":"summary_text","text":"Checking web."}],"encrypted_content":"` + gotEncrypted + `"},{"type":"reasoning","summary":[],"encrypted_content":"foreign-openai-blob"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Final grounded answer."}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"Follow up"}]}]}`

	req2 := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(turn2Body))
	req2.Header.Set("Content-Type", "application/json")
	req2 = req2.WithContext(context.WithValue(req2.Context(), ingressLabelKey{}, "openai"))
	rec2 := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 status = %d, body = %s", rec2.Code, rec2.Body.String())
	}

	if len(upstreamBodies) != 4 {
		t.Fatalf("upstream calls = %d, want 4", len(upstreamBodies))
	}

	const signedAnswer = `{"text":"Final grounded answer.","thoughtSignature":"sig-turn-1"}`
	if !strings.Contains(upstreamBodies[3], signedAnswer) ||
		strings.Count(upstreamBodies[3], "sig-turn-1") != 1 {
		t.Fatal("expected one signature on the replayed answer text")
	}

	if strings.Contains(upstreamBodies[3], "foreign-openai-blob") {
		t.Fatalf("turn 2 upstream request leaked foreign encrypted_content: %s", upstreamBodies[3])
	}
}

func TestAntigravityResponsesTextFormatAndCodexHints(t *testing.T) {
	var upstreamBody string
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			upstreamBody = string(raw)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"ok\":true}"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"totalTokenCount":13}}}`+"\n\n",
			)
		}),
	)

	const body = `{"model":"gemini-fixture","input":"Return JSON","store":false,"text":{"format":{"type":"json_schema","name":"result","schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}},"client_metadata":{"codex_version":"0.180.0"},"request_country":"US"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, "openai"))
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	if !strings.Contains(upstreamBody, `"responseMimeType":"application/json"`) ||
		!strings.Contains(upstreamBody, `"responseJsonSchema"`) {
		t.Fatalf("upstream request missing mapped text.format schema: %s", upstreamBody)
	}
}

func TestAntigravityCLITransportRegistrationAndCrashErrorMapping(t *testing.T) {
	upstream := newLoopbackHTTPServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("CLI transport called Code Assist directly at %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}),
	)
	cfg := baseConfig()
	cfg.Antigravity = config.AdapterAntigravity{
		Enabled:       true,
		Transport:     config.AdapterTransportCLI,
		BaseURL:       upstream.URL,
		ClientVersion: "1.2.3",
		Project:       "fixture-project",
		CLI: config.AdapterCLITransportConfig{
			Binary: "/nonexistent/clyde-missing-agy-binary",
		},
	}
	cfg.ModelRoutes = append(
		cfg.ModelRoutes,
		modelRouteForTest(
			"gemini-*",
			config.AdapterModelProviderAntigravity,
			config.AdapterIngressOpenAI,
			config.AdapterIngressCursor,
		),
	)

	srv, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{
			GetAuth: func(adapterresolver.ProviderID) adapterprovider.AuthLookup {
				return antigravityFixtureAuth{}
			},
			ReplyStore: testReplyStore(t),
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New with CLI transport: %v", err)
	}

	if srv.cliCapabilitiesFor(adapterresolver.ProviderAntigravity) == nil {
		t.Fatal("missing Antigravity CLI capabilities")
	}

	const body = `{"model":"gemini-fixture","messages":[{"role":"user","content":"hello"}]}`

	openAIStatus, openAIErr := serveOpenAIJSON(t, srv, "/v1/chat/completions", "openai", body)
	if openAIStatus != http.StatusServiceUnavailable {
		t.Fatalf("OpenAI status = %d, error = %+v, want 503", openAIStatus, openAIErr.Error)
	}

	cursorStatus, cursorErr := serveOpenAIJSON(t, srv, "/v1/chat/completions", "cursor", body)
	if cursorStatus != http.StatusBadRequest || cursorErr.Error.Type != "invalid_request_error" {
		t.Fatalf(
			"Cursor status = %d, error = %+v, want 400 invalid_request_error",
			cursorStatus,
			cursorErr.Error,
		)
	}

	const unsupportedBody = `{"model":"gemini-fixture","temperature":0.2,"messages":[{"role":"user","content":"hello"}]}`
	rejectStatus, rejectErr := serveOpenAIJSON(
		t,
		srv,
		"/v1/chat/completions",
		"openai",
		unsupportedBody,
	)
	if rejectStatus != http.StatusBadRequest || rejectErr.Error.Code != "unsupported_parameter" {
		t.Fatalf(
			"OpenAI CLI unsupported temp status = %d, error = %+v, want 400 unsupported_parameter",
			rejectStatus,
			rejectErr.Error,
		)
	}
}
