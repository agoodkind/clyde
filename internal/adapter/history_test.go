package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/replay"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/adapter/responsestore"
	"goodkind.io/clyde/internal/config"
)

func TestResponsesReplayStandaloneSearch(t *testing.T) {
	var requests []string
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}

			requests = append(requests, string(body))
			part := `{"text":"done"}`
			switch len(requests) {
			case 1, 3:
				part = fmt.Sprintf(
					`{"functionCall":{"id":"search-%d","name":"search_web","args":{"query":"color"}},"thoughtSignature":"signed"}`,
					len(requests),
				)
			case 2, 4:
				part = fmt.Sprintf(`{"text":"result-%d"}`, len(requests))
			}

			_, _ = fmt.Fprintf(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"parts":[%s]},"finishReason":"STOP"}]}}`+"\n\n",
				part,
			)
		}),
	)
	srv.deps.ReplyStore = testReplyStore(t)
	post := func(thread, history string) {
		t.Helper()
		payload := `{"model":"gemini-fixture","tools":[{"type":"web_search"},{"type":"function","name":"lookup"}],"input":[{"role":"user","content":"search"}` + history + `]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Thread-Id", thread)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "result-") {
			t.Fatalf("unexpected search response: %s", rec.Body)
		}
	}

	post("original", "")
	const history = `,{"type":"web_search_call","id":"search-1","action":{"type":"search","query":"color"}},
	{"type":"web_search_call","id":"search-3","action":{"type":"search","query":"color"}},
	{"role":"assistant","content":"Previous web search: genuine text"},{"role":"user","content":"continue"}`
	post("original", history)
	post("other", history)
	if len(requests) != 7 {
		t.Fatalf("expected five requests and two continuations, got %d", len(requests))
	}

	for _, result := range []string{"result-2", "result-4"} {
		if strings.Count(requests[5], result) != 1 || strings.Contains(requests[6], result) {
			t.Fatalf("expected %s exactly once in the originating thread", result)
		}
	}

	if strings.Count(requests[5], "Previous web search:") != 1 ||
		!strings.Contains(requests[5], "Previous web search: genuine text") {
		t.Fatal("expected only the genuine assistant message")
	}
}

func TestResponsesContinueSavedHistory(t *testing.T) {
	forwarded := make(chan string, 2)
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				t.Error(err)
			}

			forwarded <- string(body)
			_, _ = io.WriteString(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"new answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}`+"\n\n",
			)
		}),
	)
	srv.token = "history-test-token"
	srv.deps.Responses = responsestore.Store{Dir: filepath.Join(t.TempDir(), "responses")}

	const original = "resp_clyde_original"
	input := json.RawMessage(
		`[
		{"type":"message","role":"user","content":"original user"},
		{"type":"agent_message","author":"/root","recipient":"/root/worker","content":[{"type":"input_text","text":"original assignment"}]},
		{"type":"web_search_call","action":{"type":"search","query":"original query"}}
	]`,
	)
	output := json.RawMessage(
		`{"id":"resp_clyde_original","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"original answer"}]}]}`,
	)
	if err := srv.deps.Responses.Save(
		t.Context(),
		responsestore.Record{
			ID:           original,
			Input:        input,
			Output:       output,
			Provider:     "anthropic",
			UpstreamID:   "",
			Instructions: "old instructions",
		},
		time.Now(),
	); err != nil {
		t.Fatal(err)
	}

	request := func(parent, input, store, backend string) *httptest.ResponseRecorder {
		t.Helper()
		body := `{"model":"gemini-fixture","previous_response_id":"` + parent +
			`","instructions":"current instructions","input":"` + input + `","store":` + store + `}`
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+srv.token)
		req.Header.Set("Content-Type", "application/json")
		if backend != "" {
			req.Header.Set("X-Clyde-Backend", backend)
		}

		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(
			rec,
			req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, "openai")),
		)

		return rec
	}

	first := request(original, "first branch", "true", "")
	if first.Code != http.StatusOK {
		t.Fatalf("continue failed: %d %s", first.Code, first.Body.String())
	}

	var continuation struct {
		ID                 string `json:"id"`
		PreviousResponseID string `json:"previous_response_id"`
	}
	if json.Unmarshal(first.Body.Bytes(), &continuation) != nil ||
		!strings.HasPrefix(continuation.ID, responsestore.IDPrefix) ||
		continuation.PreviousResponseID != original {
		t.Fatalf("continuation response reported unexpected IDs: %s", first.Body.String())
	}

	srv.cfg.MaxChatRequestBodyBytes = new(int64)
	second := request(original, "second branch", "false", "")
	if second.Code != http.StatusOK {
		t.Fatalf("branch failed: %d %s", second.Code, second.Body.String())
	}

	for index, branch := range []string{"first branch", "second branch"} {
		body := <-forwarded
		assertForwardedHistory(t, body, branch)
		if strings.Count(body, "original assignment") != 1 ||
			strings.Contains(body, "original query") {
			t.Fatalf("expected one assignment and omitted foreign search: %s", body)
		}

		if index == 1 && strings.Contains(body, "first branch") {
			t.Fatal("the second branch used the first branch's input")
		}
	}

	saved, err := srv.deps.Responses.Read(t.Context(), continuation.ID, time.Now())
	if err != nil || !strings.Contains(string(saved.Input), "original answer") ||
		!strings.Contains(string(saved.Input), "original query") {
		t.Fatalf("the child did not save its full portable history: %v", err)
	}

	external := request("resp_external", "external parent", "false", "")
	if external.Code != http.StatusBadRequest || len(forwarded) != 0 {
		t.Fatalf("external response ID returned %d: %s", external.Code, external.Body)
	}

	missing := request("resp_clyde_missing", "unavailable parent", "false", "")
	if missing.Code != http.StatusNotFound || len(forwarded) != 0 {
		t.Fatalf(
			"unexpected result for an unavailable parent: %d %s",
			missing.Code,
			missing.Body.String(),
		)
	}

	passthrough := request(
		original,
		"unsupported backend",
		"false",
		string(BackendPassthroughOverride),
	)
	if passthrough.Code != http.StatusBadRequest ||
		!strings.Contains(
			passthrough.Body.String(),
			"saved response history requires a Clyde translation provider",
		) {
		t.Fatalf(
			"unexpected passthrough result: %d %s",
			passthrough.Code,
			passthrough.Body.String(),
		)
	}
}

func assertForwardedHistory(t *testing.T, body string, branch string) {
	t.Helper()
	last := -1

	for _, want := range []string{"original user", "original answer", branch} {
		index := strings.Index(body, want)
		if index <= last {
			t.Fatalf("missing or out-of-order %q: %s", want, body)
		}

		last = index
	}

	if !strings.Contains(body, "current instructions") ||
		strings.Contains(body, "old instructions") {
		t.Fatalf("unexpected instruction history: %s", body)
	}
}

func TestResponsesContinueAfterListenerRestart(t *testing.T) {
	const token = "restart-fixture-token"
	stateDir := t.TempDir()
	tokenPath := filepath.Join(stateDir, "adapter-token")
	if err := os.WriteFile(tokenPath, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}

	forwarded := make(chan string, 2)
	upstream := newAntigravityTestUpstream(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				t.Error(err)
			}

			select {
			case forwarded <- string(body):
			default:
				t.Error("unexpected extra generation")
			}

			_, _ = io.WriteString(
				w,
				"data: "+`{"response":{"candidates":[{"content":{"parts":[{"text":"original answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}}`+"\n\n",
			)
		}),
	)

	var savedID string
	if !t.Run(
		"save on OpenAI listener",
		func(t *testing.T) {
			openAI, _ := startHistoryRoutingListeners(t, upstream.URL, tokenPath, stateDir)
			response := postHistoryResponse(
				t,
				openAI,
				token,
				`{"model":"gemini-fixture","input":"original user","instructions":"old instructions"}`,
			)
			if !strings.HasPrefix(response.ID, responsestore.IDPrefix) {
				t.Fatalf("OpenAI listener returned an unstored response ID: %q", response.ID)
			}

			savedID = response.ID
			select {
			case <-forwarded:
			default:
				t.Fatal("initial request did not call the fixture provider")
			}
		},
	) {
		return
	}

	t.Run(
		"continue on Cursor listener",
		func(t *testing.T) {
			_, cursor := startHistoryRoutingListeners(t, upstream.URL, tokenPath, stateDir)
			const nextInput = "continued after restart"
			body := fmt.Sprintf(
				`{"model":"gemini-fixture","previous_response_id":%q,"input":%q,"instructions":"current instructions"}`,
				savedID,
				nextInput,
			)
			response := postHistoryResponse(t, cursor, token, body)
			var previousID string
			if err := json.Unmarshal(response.PreviousResponseID, &previousID); err != nil ||
				previousID != savedID || response.ID == savedID ||
				!strings.HasPrefix(response.ID, responsestore.IDPrefix) {
				t.Fatalf(
					"Cursor listener returned unexpected IDs: child %q, parent %s",
					response.ID,
					response.PreviousResponseID,
				)
			}

			select {
			case body := <-forwarded:
				assertForwardedHistory(t, body, nextInput)
			default:
				t.Fatal("continuation did not call the fixture provider")
			}
		},
	)
}

func startHistoryRoutingListeners(
	t *testing.T,
	upstreamURL string,
	tokenPath string,
	stateDir string,
) (string, string) {
	t.Helper()
	cfg := antigravityRoutingTestConfig(upstreamURL)
	cfg.RequireTokenFile = &tokenPath
	srv, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{
			GetAuth: func(id resolver.ProviderID) provider.AuthLookup {
				if id == resolver.ProviderAntigravity {
					return antigravityFixtureAuth{}
				}

				return nil
			},
			ReplyStore: replay.Store{Path: filepath.Join(stateDir, "replay.db")},
			Responses:  responsestore.Store{Dir: filepath.Join(stateDir, "responses")},
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatal(err)
	}

	return startRoutingListeners(t, srv)
}

func postHistoryResponse(t *testing.T, listener, token, body string) openai.ResponsesResponse {
	t.Helper()
	req, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		listener+"/v1/responses",
		strings.NewReader(body),
	)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = res.Body.Close() }()

	var response openai.ResponsesResponse
	if res.StatusCode != http.StatusOK {
		payload, readErr := io.ReadAll(res.Body)
		t.Fatalf(
			"Responses listener returned HTTP %d: %s, read error: %v",
			res.StatusCode,
			payload,
			readErr,
		)
	}

	if err := json.NewDecoder(res.Body).Decode(&response); err != nil ||
		response.Status != openai.ResponsesStatusCompleted {
		t.Fatalf("Responses listener returned status %q, decode error: %v", response.Status, err)
	}

	return response
}
