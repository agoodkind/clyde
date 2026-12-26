package adapter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/responsestore"
	"goodkind.io/clyde/internal/clock"
)

func TestSavedResponsesAcrossRequests(t *testing.T) {
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}}`+"\n\n",
			)
		}),
	)
	srv.token = "fixture"
	srv.deps.Responses = responsestore.Store{Dir: t.TempDir()}

	send := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("X-Request-Id", "reused-request-id")
		req = req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, "openai"))
		response := httptest.NewRecorder()
		srv.mux.ServeHTTP(response, req)

		return response
	}

	seen := make(map[string]bool)

	for _, extra := range []string{"", `,"store":true`, `,"store":false`} {
		rec := send(
			http.MethodPost,
			"/v1/responses",
			`{"model":"gemini-fixture","input":"hello"`+extra+"}",
		)
		var saved struct {
			ID    string
			Store bool
		}
		if err := json.Unmarshal(
			rec.Body.Bytes(),
			&saved,
		); err != nil || rec.Code != http.StatusOK ||
			saved.ID == "" {
			t.Fatalf("completion failed: %d %s", rec.Code, rec.Body)
		}

		path := "/v1/responses/" + saved.ID
		loaded := send(http.MethodGet, path, "")
		wantSaved := extra != `,"store":false`
		if !wantSaved {
			if loaded.Code != http.StatusNotFound || saved.Store {
				t.Fatalf("disabled storage returned %d", loaded.Code)
			}

			continue
		}

		if !saved.Store || !strings.HasPrefix(saved.ID, responsestore.IDPrefix) || seen[saved.ID] ||
			loaded.Code != http.StatusOK ||
			!strings.Contains(loaded.Body.String(), "answer") {
			t.Fatalf("could not read response: %d %s", loaded.Code, loaded.Body)
		}

		seen[saved.ID] = true

		record, err := srv.deps.Responses.Read(t.Context(), saved.ID, clock.Now())
		const expectedInput = `[{"type":"message","role":"user","content":"hello"}]`
		if err != nil || string(record.Input) != expectedInput {
			t.Fatalf("buffered request saved input %s, %v", record.Input, err)
		}

		if deleted := send(http.MethodDelete, path, ""); deleted.Code != http.StatusOK {
			t.Fatalf("could not delete response: %d %s", deleted.Code, deleted.Body)
		}

		if missing := send(http.MethodGet, path, ""); missing.Code != http.StatusNotFound {
			t.Fatalf("deleted response returned %d", missing.Code)
		}
	}

	stream := send(
		http.MethodPost,
		"/v1/responses",
		`{"model":"gemini-fixture","stream":true,"input":[{"role":"user","content":"streamed","future_input":true}]}`,
	)
	var completed struct {
		Type     string
		Response struct{ ID string }
	}

	for _, line := range strings.Split(stream.Body.String(), "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			if err := json.Unmarshal([]byte(data), &completed); err != nil {
				t.Fatal(err)
			}
		}
	}

	if completed.Type != "response.completed" || completed.Response.ID == "" {
		t.Fatalf("invalid streaming response: %d %s", stream.Code, stream.Body)
	}

	record, err := srv.deps.Responses.Read(t.Context(), completed.Response.ID, clock.Now())
	if err != nil ||
		string(record.Input) != `[{"role":"user","content":"streamed","future_input":true}]` {
		t.Fatalf("streaming input missing from storage: %s, %v", record.Input, err)
	}

	request := httptest.NewRequest(http.MethodGet, "/v1/responses/"+completed.Response.ID, nil)
	unauthorized := httptest.NewRecorder()
	srv.mux.ServeHTTP(unauthorized, request)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated read returned %d", unauthorized.Code)
	}
}
