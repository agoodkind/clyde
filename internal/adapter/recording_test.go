package adapter

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/clock"
)

func TestStreamedCapture(t *testing.T) {
	const payload = `{"input":[{"content":"sample-value"},{"metadata":{"api_key":{"list":["sample-value"]}}}]}`

	for _, mode := range []struct {
		name string
		raw  bool
	}{
		{"redacted", false},
		{"raw", true},
	} {
		t.Run(
			mode.name,
			func(t *testing.T) {
				store, path := openIngressTestStore(t)
				server := ingressTestServer(store, true)
				var setting string
				if mode.raw {
					setting = "debug_raw_responses_capture = true\n"
				}

				cfg, err := loadChatAdapterConfig(t, setting)
				if err != nil {
					t.Fatal(err)
				}

				server.cfg.DebugRawResponsesCapture = cfg.Adapter.DebugRawResponsesCapture
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				req.Header.Set("Authorization", "Bearer sample-header")
				req.Header.Set("Content-Encoding", "zstd")
				req.Header.Set("Content-Type", "application/json")
				handler := &handlerCtx{Request: req, Writer: httptest.NewRecorder()}
				stream, err := server.beginStreamedCapture(t.Context(), handler)
				if err != nil {
					t.Fatal(err)
				}

				if _, err = os.Stat(stream.Name()); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected unlinked capture: %v", err)
				}

				if _, err = stream.Write([]byte(payload)); err != nil {
					t.Fatal(err)
				}

				if _, err = handler.Writer.Write(
					[]byte(`{"echo":"sample-value sample-header"}`),
				); err != nil {
					t.Fatal(err)
				}

				stream.finish(t.Context(), handler, clock.Now(), nil)

				if _, err = stream.Stat(); !errors.Is(err, os.ErrClosed) {
					t.Fatalf("expected closed capture: %v", err)
				}

				if err = store.Close(context.Background(), "test"); err != nil {
					t.Fatal(err)
				}

				db := openIngressVerifier(t, path)
				request := ingressBody(t, db, "request")
				if mode.raw && string(request) != payload {
					t.Fatal("raw capture changed the request")
				}

				if !mode.raw && (bytes.Contains(request, []byte("sample-value")) ||
					!bytes.Contains(request, []byte("[REDACTED]"))) {
					t.Fatal("request redaction failed")
				}

				response := ingressBody(t, db, "response")
				if bytes.Contains(response, []byte("sample-")) ||
					!bytes.Contains(response, []byte("[REDACTED]")) {
					t.Fatal("response redaction failed")
				}
			},
		)
	}
}

func TestStreamedCaptureHandler(t *testing.T) {
	store, path := openIngressTestStore(t)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil || !bytes.Contains(body, []byte("sample-value")) {
			t.Error("provider request lost content")
		}

		w.Header().Set("Content-Type", "text/event-stream")
		const reply = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"sample-value"}]},` +
			`"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":1,"totalTokenCount":3}}}`
		_, _ = io.WriteString(w, reply+"\n\n")
	})
	server := newAntigravityRoutingServer(t, upstream)
	server.cfg.CaptureIngress = true
	server.deps.CaptureStore = store
	const body = `{"model":"gemini-fixture","input":[{"role":"user","content":"sample-value"}],"stream":true}`
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer sample-value")
	request.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	sdkHandler(server, "openai").ServeHTTP(rec, request)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "sample-value") {
		t.Fatalf("missing upstream reply, status %d", rec.Code)
	}

	if err := store.Close(context.Background(), "test"); err != nil {
		t.Fatal(err)
	}

	db := openIngressVerifier(t, path)

	for _, stage := range []string{"request", "response"} {
		stored := ingressBody(t, db, stage)
		if bytes.Contains(stored, []byte("sample-value")) ||
			!bytes.Contains(stored, []byte("[REDACTED]")) {
			t.Fatalf("failed to redact %s", stage)
		}
	}
}
