package adapter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLegacyFunctionHistoryWithoutDeclarations(t *testing.T) {
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Error(err)
			}

			const call = `"functionCall":{"id":"call_legacy_1","name":"lookup"`
			const result = `"functionResponse":{"id":"call_legacy_1","name":"lookup"`
			if !strings.Contains(string(body), call) || !strings.Contains(string(body), result) {
				t.Errorf("missing matching function call and result: %s", body)
			}

			_, _ = io.WriteString(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"42"}]},"finishReason":"STOP"}]}}`+"\n\n",
			)
		}),
	)

	body := `{"model":"gemini-fixture","messages":[{"role":"user","content":"Find the value."},{"role":"assistant","function_call":{"name":"lookup","arguments":"{}"}},{"role":"function","name":"lookup","content":"42"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(
		rec,
		req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, "openai")),
	)

	var response ChatResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &response) != nil ||
		len(response.Choices) != 1 {
		t.Fatalf("legacy function result: %d %s", rec.Code, rec.Body.String())
	}

	var content string
	if err := json.Unmarshal(response.Choices[0].Message.Content, &content); err != nil {
		t.Fatal(err)
	}

	answer, _, _ := strings.Cut(content, "\n")
	if answer != "42" {
		t.Fatalf("legacy function result: got %q, want 42", answer)
	}
}

func TestLegacyFunctionRoundTrip(t *testing.T) {
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Error(err)
			}

			if !strings.Contains(string(body), `"functionDeclarations":[{"name":"lookup"`) ||
				!strings.Contains(string(body), `"allowedFunctionNames":["lookup"]`) {
				t.Errorf("missing function or selection: %s", body)
			}

			_, _ = io.WriteString(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call","name":"lookup","args":{"x":1}}}]},"finishReason":"STOP"}]}}`+"\n\n",
			)
		}),
	)

	for _, stream := range []string{"true", "false"} {
		body := `{"model":"gemini-fixture","messages":[{"role":"user","content":"query"}],"functions":[{"name":"lookup","parameters":{"type":"object"}}],"function_call":{"name":"lookup"},"stream":` + stream + "}"
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(
			rec,
			req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, "openai")),
		)
		answer := rec.Body.String()

		if rec.Code != http.StatusOK ||
			!strings.Contains(answer, `"function_call":{"name":"lookup"`) ||
			!strings.Contains(answer, `"finish_reason":"function_call"`) ||
			strings.Contains(answer, `"tool_calls"`) {
			t.Fatalf("legacy response: %d %s", rec.Code, answer)
		}

		if stream == "false" && !json.Valid(rec.Body.Bytes()) {
			t.Fatal("invalid completion")
		}
	}
}
