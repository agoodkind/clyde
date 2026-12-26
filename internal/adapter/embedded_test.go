package adapter

import (
	"fmt"
	"io"
	"net/http"
	"testing"
)

func TestEmbeddedGoogleError(t *testing.T) {
	const failure = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Too many requests","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"30s"}]}}`

	for _, frame := range []string{failure, "data: " + failure + "\n\n"} {
		server := newAntigravityRoutingServer(
			t,
			http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, frame)
			}),
		)

		for _, tc := range []struct{ path, input string }{
			{"/v1/chat/completions", `"messages":[{"role":"user","content":"hello"}]`},
			{"/v1/responses", `"input":"hello"`},
		} {
			for _, stream := range []bool{false, true} {
				body := fmt.Sprintf(`{"model":"gemini-fixture",%s,"stream":%t}`, tc.input, stream)
				status, response := serveOpenAIJSON(t, server, tc.path, "openai", body)
				if status != http.StatusTooManyRequests ||
					response.Error.Message != "Too many requests" ||
					response.Error.Type != "rate_limit_error" {
					t.Fatalf(
						"OpenAI %s stream=%t: HTTP %d, error %+v",
						tc.path,
						stream,
						status,
						response.Error,
					)
				}

				status, response = serveOpenAIJSON(t, server, tc.path, "cursor", body)
				if status != http.StatusBadRequest ||
					response.Error.Type != "invalid_request_error" {
					t.Fatalf(
						"Cursor %s stream=%t: HTTP %d, error %+v",
						tc.path,
						stream,
						status,
						response.Error,
					)
				}
			}
		}
	}
}
