package adapter

import (
	"net/http"
	"testing"
)

func TestRejectUnsupportedSerialToolCalls(t *testing.T) {
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Error("unexpected generation request")
			w.WriteHeader(http.StatusBadRequest)
		}),
	)

	for _, surface := range []string{"cursor", "openai"} {
		for path, body := range map[string]string{
			"/v1/chat/completions": `{"model":"gemini-fixture","messages":[{"role":"user","content":"pick"}],"parallel_tool_calls":false,"tools":[{"type":"function","function":{"name":"pick"}}]}`,
			"/v1/responses":        `{"model":"gemini-fixture","input":"pick","parallel_tool_calls":false,"tools":[{"type":"function","name":"pick"}]}`,
		} {
			status, response := serveOpenAIJSON(t, srv, path, surface, body)
			if status != http.StatusBadRequest || response.Error.Param != "parallel_tool_calls" {
				t.Errorf("%s %s: status %d, error %+v", surface, path, status, response.Error)
			}
		}
	}
}
