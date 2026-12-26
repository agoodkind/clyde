package adapter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"goodkind.io/clyde/internal/adapter/anthropic"
)

func TestNativeAnthropicResponseDelivery(t *testing.T) {
	const body = `{"id":"msg_test","type":"message","content":[]}`
	var executor anthropic.RequestExecutor
	executor.Acquire = func(context.Context) error { return nil }
	released := false
	executor.Release = func() { released = true }
	executor.Send = func(context.Context, anthropic.Request) (*http.Response, error) {
		upstream := httptest.NewRecorder()
		upstream.Header().Set("Content-Type", "application/json")
		upstream.Header().Set("Request-Id", "req_test")
		_, _ = upstream.WriteString(body)

		return upstream.Result(), nil
	}

	var prepared anthropic.PreparedRequest
	prepared.NativeIngress = true
	writer := newNativeAnthropicJSONWriter()
	writer.status = http.StatusTeapot
	if _, err := executor.Execute(t.Context(), prepared, writer); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	writer.writeTo(response)
	if response.Code != http.StatusOK || response.Header().Get("Request-Id") != "req_test" ||
		response.Body.String() != body || !released {
		t.Fatalf("native response = %v, released = %t", response, released)
	}
}
