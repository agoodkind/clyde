package adapter

import (
	"bytes"
	"net/http"
	"testing"
)

func TestCursorChatDecodesReasoningEffort(t *testing.T) {
	upstream := newConformanceUpstream(conformanceUsageWithoutDetails)
	listeners := startConformanceServer(t, upstream)

	const route = "/v1/chat/completions"
	const stringRequest = `{"model":"gpt-future","messages":[{"role":"user","content":"hi"}],"reasoning":"high"}`
	const objectRequest = `{"model":"gpt-future","messages":[{"role":"user","content":"hi"}],"reasoning":{"effort":"high"}}`
	const conflictingRequest = `{"model":"gpt-future","messages":[{"role":"user","content":"hi"}],"reasoning":"high","reasoning_effort":"low"}`

	for _, body := range []string{stringRequest, objectRequest} {
		response := postConformance(t, listeners.cursor+route, body)
		if response.status != http.StatusOK {
			t.Fatalf("Cursor chat status = %d; body=%s", response.status, response.body)
		}

		request := drainConformanceRequest(t, upstream)
		if request.Reasoning == nil || request.Reasoning.Effort != "high" {
			t.Fatalf("Codex reasoning = %+v, want high effort", request.Reasoning)
		}
	}

	conflict := postConformance(t, listeners.cursor+route, conflictingRequest)
	if conflict.status != http.StatusBadRequest ||
		!bytes.Contains(conflict.body, []byte("conflicting reasoning effort fields")) {
		t.Fatalf("Cursor effort conflict status = %d; body=%s", conflict.status, conflict.body)
	}

	generic := postConformance(t, listeners.openAI+route, stringRequest)
	if generic.status != http.StatusBadRequest ||
		!bytes.Contains(generic.body, []byte("invalid_json")) {
		t.Fatalf("OpenAI chat status = %d; body=%s", generic.status, generic.body)
	}
}
