package adapter

import (
	"net/http"
	"strings"
	"testing"
)

func TestOpenAIListenersRejectInvalidAuthentication(t *testing.T) {
	srv := newPassthroughOverrideTestServer(t, "https://example.invalid/v1")
	srv.token = "required"

	openAI, cursor := startRoutingListeners(t, srv)
	for _, tc := range []struct {
		base   string
		status int
		kind   string
	}{
		{openAI, http.StatusUnauthorized, "authentication_error"},
		{cursor, http.StatusBadRequest, "invalid_request_error"},
	} {
		response := sendConformance(t, http.MethodGet, tc.base+"/v1/models", "")
		failure := decodeErrorEnvelope(t, response.body)
		if response.status != tc.status || failure.Type != tc.kind ||
			failure.Code != "unauthorized" {
			t.Fatalf("authentication error = %d %+v", response.status, failure)
		}
	}
}

func TestResponsesPassthroughErrorByListener(t *testing.T) {
	upstream := newLoopbackHTTPServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write(
				[]byte(
					`{"error":{"code":"rate_limit_exceeded","message":"quota exceeded","param":"model","type":"rate_limit_error"}}`,
				),
			)
		}),
	)
	server := newPassthroughOverrideTestServer(t, upstream.URL+"/v1")
	openAI, cursor := startRoutingListeners(t, server)
	const body = `{"model":"local-model","input":"hello"}`
	standard := postConformance(t, openAI+"/v1/responses", body)
	failure := decodeErrorEnvelope(t, standard.body)
	if standard.status != http.StatusTooManyRequests || standard.header.Get("Retry-After") != "5" ||
		failure.Type != "rate_limit_error" || failure.Code != "rate_limit_exceeded" ||
		failure.Param != "model" || failure.Message != "quota exceeded" {
		t.Fatalf("unexpected OpenAI error %d %s", standard.status, standard.body)
	}

	client := postConformance(t, cursor+"/v1/responses", body)
	failure = decodeErrorEnvelope(t, client.body)
	if client.status != http.StatusBadRequest || failure.Type != "invalid_request_error" ||
		failure.Code != "upstream_rate_limited" || !strings.Contains(
		failure.Message,
		"quota exceeded",
	) {
		t.Fatalf("unexpected Cursor error %d %s", client.status, client.body)
	}
}

func TestOpenAIConformanceUpstreamFailureStatusByListener(t *testing.T) {
	tests := []struct {
		name           string
		upstreamStatus int
		wantOpenAI     int
		wantOpenAIType string
	}{
		{
			name:           "rate limit",
			upstreamStatus: http.StatusTooManyRequests,
			wantOpenAI:     http.StatusTooManyRequests,
			wantOpenAIType: "rate_limit_error",
		},
		{
			name:           "upstream capacity",
			upstreamStatus: 529,
			wantOpenAI:     529,
			wantOpenAIType: "server_error",
		},
		{
			name:           "server error",
			upstreamStatus: http.StatusInternalServerError,
			wantOpenAI:     http.StatusInternalServerError,
			wantOpenAIType: "server_error",
		},
		{
			name:           "overloaded",
			upstreamStatus: http.StatusServiceUnavailable,
			wantOpenAI:     http.StatusServiceUnavailable,
			wantOpenAIType: "service_unavailable_error",
		},
	}
	for _, test := range tests {
		t.Run(
			test.name,
			func(t *testing.T) {
				upstream := newFailingConformanceUpstream(
					test.upstreamStatus,
					`{"error":{"message":"upstream said no"}}`,
				)
				reply := upstream.reply
				upstream.reply = func(w http.ResponseWriter) {
					w.Header().Set("Retry-After", "30")
					reply(w)
				}
				cfg := baseConfig()
				disableCodexTestRetries(&cfg)
				listeners := startConformanceServerWithConfig(t, upstream, cfg)
				body := `{"model":"gpt-future","messages":[{"role":"user","content":"hi"}]}`

				openAI := postConformance(t, listeners.openAI+"/v1/chat/completions", body)
				drainConformanceRequest(t, upstream)
				openAIError := decodeErrorEnvelope(t, openAI.body)
				if openAI.status != test.wantOpenAI || openAIError.Type != test.wantOpenAIType {
					t.Fatalf(
						"OpenAI listener = %d %q, want %d %q; body=%s",
						openAI.status,
						openAIError.Type,
						test.wantOpenAI,
						test.wantOpenAIType,
						openAI.body,
					)
				}

				if openAI.header.Get("X-Clyde-Listener") != "openai" ||
					openAI.header.Get("Retry-After") != "30" {
					t.Fatalf("unexpected OpenAI response headers: %v", openAI.header)
				}

				if openAIError.Message != "upstream said no" {
					t.Fatalf(
						"OpenAI listener message = %q, want upstream diagnostic",
						openAIError.Message,
					)
				}

				cursor := postConformance(t, listeners.cursor+"/v1/chat/completions", body)
				drainConformanceRequest(t, upstream)
				cursorError := decodeErrorEnvelope(t, cursor.body)
				if cursor.status != http.StatusBadRequest ||
					cursorError.Type != "invalid_request_error" {
					t.Fatalf(
						"Cursor listener = %d %q, want 400 invalid_request_error; body=%s",
						cursor.status,
						cursorError.Type,
						cursor.body,
					)
				}

				if cursor.header.Get("X-Clyde-Listener") != "cursor" ||
					!strings.HasPrefix(cursorError.Code, "upstream_") {
					t.Fatalf(
						"unexpected Cursor listener or code: %q %q",
						cursor.header.Get("X-Clyde-Listener"),
						cursorError.Code,
					)
				}

				if !strings.Contains(cursorError.Message, "upstream said no") {
					t.Fatalf(
						"Cursor listener message = %q, want upstream diagnostic",
						cursorError.Message,
					)
				}
			},
		)
	}
}
