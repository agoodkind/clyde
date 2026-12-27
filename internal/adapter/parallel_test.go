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

func TestAntigravitySerialToolCallsEmulated(t *testing.T) {
	var capturedBody string
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			capturedBody = string(raw)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"pick","args":{"n":1}},"thoughtSignature":"sig-1"},{"functionCall":{"id":"call-2","name":"pick","args":{"n":2}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}}`+"\n\n",
			)
		}),
	)

	for _, surface := range []string{"cursor", "openai"} {
		const chatBody = `{"model":"gemini-fixture","messages":[{"role":"user","content":"pick"}],"parallel_tool_calls":false,"tools":[{"type":"function","function":{"name":"pick","parameters":{"type":"object","properties":{"n":{"type":"number"}}}}}]}`
		req := httptest.NewRequest(
			http.MethodPost,
			"/v1/chat/completions",
			strings.NewReader(chatBody),
		)
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, surface))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s chat status = %d, body = %s", surface, rec.Code, rec.Body.String())
		}

		if !strings.Contains(capturedBody, "Call at most one function per turn") {
			t.Fatalf("%s chat missing serial tool instruction: %s", surface, capturedBody)
		}

		var chatResp struct {
			Choices []struct {
				Message struct {
					ToolCalls []struct {
						ID string `json:"id"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &chatResp); err != nil {
			t.Fatalf("unmarshal chat response: %v", err)
		}

		if len(chatResp.Choices) != 1 || len(chatResp.Choices[0].Message.ToolCalls) != 1 {
			t.Fatalf("%s chat tool_calls = %+v, want exactly 1", surface, chatResp.Choices)
		}

		const respBody = `{"model":"gemini-fixture","input":"pick","parallel_tool_calls":false,"tools":[{"type":"function","name":"pick","parameters":{"type":"object","properties":{"n":{"type":"number"}}}}]}`
		rreq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(respBody))
		rreq.Header.Set("Content-Type", "application/json")
		rreq = rreq.WithContext(context.WithValue(rreq.Context(), ingressLabelKey{}, surface))
		rrec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rrec, rreq)
		if rrec.Code != http.StatusOK {
			t.Fatalf("%s responses status = %d, body = %s", surface, rrec.Code, rrec.Body.String())
		}

		var respObj struct {
			Output []struct {
				Type string `json:"type"`
			} `json:"output"`
		}
		if err := json.Unmarshal(rrec.Body.Bytes(), &respObj); err != nil {
			t.Fatalf("unmarshal responses object: %v", err)
		}

		callCount := 0

		for _, item := range respObj.Output {
			if item.Type == "function_call" {
				callCount++
			}
		}

		if callCount != 1 {
			t.Fatalf(
				"%s responses function_call count = %d, want 1 (%s)",
				surface,
				callCount,
				rrec.Body.String(),
			)
		}
	}
}
