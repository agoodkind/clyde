package adapter

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAntigravityPromptBlock(t *testing.T) {
	const blocked = `data: {"response":{"promptFeedback":{"blockReason":"SAFETY","blockReasonMessage":"blocked-example"},"usageMetadata":{"promptTokenCount":10,"totalTokenCount":10}}}` + "\n\n"
	send := func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, blocked)
	}
	server := newAntigravityRoutingServer(t, http.HandlerFunc(send))

	for _, tc := range []struct {
		path   string
		input  string
		finish string
	}{
		{
			"/v1/chat/completions",
			`"messages":[{"role":"user","content":"hello"}]`,
			`"finish_reason":"content_filter"`,
		},
		{"/v1/responses", `"input":"hello"`, `"status":"incomplete"`},
	} {
		for _, stream := range []bool{false, true} {
			for _, listener := range []string{"openai", "cursor"} {
				const format = `{"model":"gemini-fixture",%s,"stream":%t}`
				payload := fmt.Sprintf(format, tc.input, stream)
				ctx := context.WithValue(t.Context(), ingressLabelKey{}, listener)
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				server.mux.ServeHTTP(rec, req.WithContext(ctx))
				body := rec.Body.String()
				if rec.Code != http.StatusOK || !strings.Contains(body, tc.finish) ||
					!strings.Contains(body, "blocked-example") ||
					!strings.Contains(body, "content_filter") {
					t.Errorf("blocked prompt returned HTTP %d, %s", rec.Code, body)
				}
			}
		}
	}
}
