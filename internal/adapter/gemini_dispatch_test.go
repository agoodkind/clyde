package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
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

func newAntigravityRoutingServer(t *testing.T, upstream http.Handler) *Server {
	t.Helper()
	wire := httptest.NewServer(upstream)
	t.Cleanup(wire.Close)

	_, port, err := net.SplitHostPort(strings.TrimPrefix(wire.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}

	cfg := baseConfig()
	cfg.Antigravity = config.AdapterAntigravity{
		Enabled:       true,
		BaseURL:       "http://" + net.JoinHostPort("localhost", port),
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
