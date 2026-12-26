package adapter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"goodkind.io/clyde/internal/adapter/responsestore"
	"goodkind.io/clyde/internal/config"
)

const (
	firstCall    = `{"type":"function_call","call_id":"call_first_0","name":"read","arguments":"{\"key\":1}"}`
	secondCall   = `{"type":"function_call","call_id":"call_first_1","name":"check","arguments":"{\"key\":2}"}`
	firstResult  = `{"type":"function_call_output","call_id":"call_first_0","output":"red"}`
	secondResult = `{"type":"function_call_output","call_id":"call_first_1","output":""}`
	storedInput  = `[{"type":"message","role":"user","content":"inspect"}]`
)

func continueToolTurn(
	t *testing.T,
	srv *Server,
	source string,
	model string,
	input string,
	output string,
	next string,
) *httptest.ResponseRecorder {
	t.Helper()
	srv.token = uuid.NewString()
	srv.deps.Responses = responsestore.Store{Dir: t.TempDir()}
	record := responsestore.Record{
		ID:         "resp_clyde_previous",
		Provider:   source,
		UpstreamID: "resp_origin",
		Input:      json.RawMessage(input),
		Output:     json.RawMessage(output),
	}
	if err := srv.deps.Responses.Save(t.Context(), record, time.Now()); err != nil {
		t.Fatal(err)
	}

	body := `{"model":"` + model + `","previous_response_id":"resp_clyde_previous","input":[` + next + `]}`

	return postReplayTurn(t, srv, "openai", body)
}

func postReplayTurn(t *testing.T, srv *Server, listener, body string) *httptest.ResponseRecorder {
	t.Helper()
	ctx := context.WithValue(t.Context(), ingressLabelKey{}, listener)
	req := httptest.NewRequestWithContext(
		ctx,
		http.MethodPost,
		"/v1/responses",
		strings.NewReader(body),
	)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+srv.token)
	response := httptest.NewRecorder()
	srv.mux.ServeHTTP(response, req)

	return response
}

func TestContinueToolCallsOnCodex(t *testing.T) {
	const opaque = `{"type":"reasoning","id":"rs_private","summary":[{"type":"summary_text","text":"summary"}],"encrypted_content":"private"}`

	for _, tc := range []struct {
		name, source, originModel string
		drop, encrypted           bool
	}{
		{"matching", "codex", "gpt-future", false, true},
		{"different provider", "antigravity", "gemini-fixture", false, false},
		{"disabled", "codex", "gpt-future", true, false},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				fakes := newRoutingFakeEndpoints(t)
				cfg := baseConfig()
				if tc.drop {
					cfg.Codex.Reasoning.RoundTripEncrypted = config.CodexRoundTripEncryptedDrop
				}

				srv := newRoutingIntegrationServerWithConfig(t, fakes, cfg)
				output := `{"model":"` + tc.originModel + `","output":[` + opaque + "," + firstCall + "," + secondCall + "]}"
				result := continueToolTurn(
					t,
					srv,
					tc.source,
					"gpt-future",
					storedInput,
					output,
					secondResult+","+firstResult,
				)
				if result.Code != 200 || len(fakes.codexReqs) != 1 {
					t.Fatalf("continuation %d: %s", result.Code, result.Body)
				}

				request := <-fakes.codexReqs
				items := request.Input
				if len(items) < 5 {
					t.Fatalf("lost tool history: %+v", items)
				}

				if tc.encrypted {
					if items[1].ID != "rs_private" || items[1].EncryptedContent != "private" ||
						len(items[1].Summary) != 1 {
						t.Fatalf("lost native reasoning: %+v", items)
					}

					items = items[1:]
				} else {
					encoded, err := json.Marshal(items)
					if err != nil || strings.Contains(string(encoded), "private") {
						t.Fatal("restored incompatible reasoning")
					}
				}

				if len(items) != 5 || items[1].Name != "read" || items[2].Name != "check" ||
					items[3].CallID != items[2].CallID || items[4].CallID != items[1].CallID ||
					string(items[3].Output) != `""` || string(items[4].Output) != `"red"` {
					t.Fatalf("tool results did not match their calls: %+v", items)
				}

				var child struct{ ID string }
				if json.Unmarshal(result.Body.Bytes(), &child) != nil {
					t.Fatal("invalid response")
				}

				saved, err := srv.deps.Responses.Read(t.Context(), child.ID, time.Now())
				if err != nil || strings.Contains(
					string(saved.Input),
					"rs_private",
				) != tc.encrypted {
					t.Fatalf("incorrect reasoning history in child: %v", err)
				}
			},
		)
	}
}

func TestRejectInvalidSavedToolResults(t *testing.T) {
	fakes := newRoutingFakeEndpoints(t)
	srv := newRoutingIntegrationServer(t, fakes)

	output := `{"model":"claude-future","output":[` + firstCall + "]}"
	for _, input := range []string{
		secondResult,
		`{"type":"message","role":"user","content":"continue"}`,
		firstResult + "," + firstResult,
		firstCall + "," + firstResult,
	} {
		response := continueToolTurn(t, srv, "anthropic", "gpt-future", storedInput, output, input)
		if response.Code != http.StatusBadRequest || len(fakes.codexReqs) > 0 {
			t.Fatalf(
				"invalid tool history returned %d and made %d calls",
				response.Code,
				len(fakes.codexReqs),
			)
		}
	}
}

func TestSavedGeminiSignatureScope(t *testing.T) {
	probe := responsesReplayProbe{store: testReplyStore(t), listener: "openai"}
	calls, _ := probe.post(
		t,
		"",
		"",
		`{"functionCall":{"name":"check","args":{"k":1}},"thoughtSignature":"signature-one"}`,
	)
	raw, err := json.Marshal(calls)
	if err != nil || len(calls) != 1 {
		t.Fatal("expected one saved call")
	}

	output := `{"output":` + string(raw) + "}"
	next := `{"type":"function_call_output","call_id":"` + calls[0].CallID + `","output":"done"}`

	for _, source := range []string{"antigravity", "codex"} {
		captured := make(chan replayObservation, 1)
		srv := newAntigravityRoutingServer(
			t,
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				captured <- observeReplay(t, r.Body)
				_, _ = io.WriteString(
					w,
					`data: {"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":1,"totalTokenCount":5}}}`+"\n\n",
				)
			}),
		)
		srv.deps.ReplyStore = probe.store
		response := continueToolTurn(t, srv, source, "gemini-fixture", storedInput, output, next)
		if response.Code != 200 || len(captured) != 1 {
			t.Fatalf("replay failed: %d %s", response.Code, response.Body)
		}

		wire := <-captured
		if len(wire.calls) != 1 ||
			(wire.calls[0].signature == "signature-one") != (source == "antigravity") {
			t.Fatalf("wrong signature for %s: %+v", source, wire.calls)
		}
	}
}

func TestCodexHistoryOnGemini(t *testing.T) {
	captured := make(chan string, 1)
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			captured <- string(body)
			_, _ = io.WriteString(
				w,
				`data: {"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":1,"totalTokenCount":5}}}`+"\n\n",
			)
		}),
	)
	output := `{"model":"gpt-future","output":[{"type":"reasoning","id":"rs_private","encrypted_content":"private"},` + firstCall + "]}"
	response := continueToolTurn(
		t,
		srv,
		"codex",
		"gemini-fixture",
		storedInput,
		output,
		firstResult,
	)
	if response.Code != 200 || len(captured) != 1 {
		t.Fatalf("continuation %d: %s", response.Code, response.Body)
	}

	data := <-captured
	if strings.Count(data, "call_first_0") != 2 || !strings.Contains(data, "red") ||
		strings.Contains(data, "private") {
		t.Fatalf("incorrect Gemini replay: %s", data)
	}
}
