package codex_test

import (
	"encoding/json"
	"testing"

	"goodkind.io/clyde/internal/adapter/codex"
)

func TestSerialToolChoiceOnWebSocket(t *testing.T) {
	frame, err := codex.MarshalResponseCreateWsRequest(
		codex.ResponseCreateRequestFromHTTP(codex.HTTPTransportRequest{ParallelToolCalls: false}),
	)
	if err != nil {
		t.Fatal(err)
	}

	var request struct {
		Parallel *bool `json:"parallel_tool_calls"`
	}
	if err := json.Unmarshal(frame, &request); err != nil {
		t.Fatal(err)
	}

	if request.Parallel == nil || *request.Parallel {
		t.Errorf("missing serial tool limit in %s", frame)
	}
}
