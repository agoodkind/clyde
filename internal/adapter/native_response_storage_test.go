package adapter

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"goodkind.io/clyde/internal/adapter/codex"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/adapter/responsestore"
	"goodkind.io/clyde/internal/clock"
)

const nativeStoredResponse = `{"id":"resp-provider","status":"completed","output":[{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"}],"usage":{"input_tokens":4,"output_tokens":6},"future_metadata":{"opaque":true}}`

func TestSavedNativeCodexResponses(t *testing.T) {
	completed := "event: response.completed\r\ndata: {\"type\":\"response.completed\",\r\n" +
		"data: \"response\":" + nativeStoredResponse + "}\r\n\r\n"
	incomplete := "event: response.incomplete\n" +
		`data: {"type":"response.incomplete","response":{"id":"resp-provider","status":"incomplete"}}` +
		"\n\n"

	for _, test := range []struct {
		name       string
		body       string
		encoding   string
		stream     bool
		store      string
		wantRecord bool
	}{
		{name: "default SSE", body: completed, stream: true, wantRecord: true},
		{
			name:       "zstd JSON",
			body:       nativeStoredResponse,
			encoding:   "zstd",
			store:      "true",
			wantRecord: true,
		},
		{name: "zstd SSE", body: completed, encoding: "zstd", stream: true, wantRecord: true},
		{name: "incomplete SSE", body: incomplete, stream: true},
		{name: "store false", body: completed, stream: true, store: "false"},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				wire := []byte(test.body)
				if test.encoding == "zstd" {
					wire = zstdEncodeNativeResponseBody(t, wire)
				}

				upstream := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, upstreamRequest *http.Request) {
						if test.store == "true" {
							body, err := io.ReadAll(upstreamRequest.Body)
							if err != nil {
								t.Error(err)
							}

							decoded := zstdDecodeNativeResponseBody(t, body)
							const expected = `{"model":"gpt-native","input":"native","instructions":"Keep the answer short.","store":false}`
							if string(decoded) != expected {
								t.Error(
									"Clyde changed fields other than store in the native request",
								)
							}
						}

						if test.stream {
							w.Header().Set("Content-Type", "text/event-stream")
						} else {
							w.Header().Set("Content-Type", "application/json")
						}

						if test.encoding != "" {
							w.Header().Set("Content-Encoding", test.encoding)
						}

						_, _ = w.Write(wire)
					}),
				)
				t.Cleanup(upstream.Close)

				srv := savedNativeResponsesServer(t, upstream.URL)
				request := nativeSavedResponseRequest(t, test.stream, test.store)
				if test.store == "true" {
					body, err := io.ReadAll(request.Body)
					if err != nil {
						t.Fatal(err)
					}

					compressed := zstdEncodeNativeResponseBody(t, body)
					request.Body = io.NopCloser(bytes.NewReader(compressed))
					request.ContentLength = int64(len(compressed))
					request.Header.Set("Content-Encoding", "zstd")
				}

				response := httptest.NewRecorder()
				srv.mux.ServeHTTP(response, request)
				if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), wire) ||
					response.Header().Get("Content-Encoding") != test.encoding {
					t.Fatalf(
						"native response changed: status %d, headers %v",
						response.Code,
						response.Header(),
					)
				}

				localID := response.Header().Get(storedResponseHeader)
				if test.store == "false" {
					if localID != "" {
						t.Fatal("disabled storage included a local response ID")
					}

					path := filepath.Join(srv.deps.Responses.Dir, "index.db")
					if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("disabled storage opened the response database: %v", err)
					}

					return
				}

				if !strings.HasPrefix(localID, responsestore.IDPrefix) {
					t.Fatalf("native response returned the wrong local ID: %q", localID)
				}

				record, err := srv.deps.Responses.Read(t.Context(), localID, clock.Now())
				if !test.wantRecord {
					if !errors.Is(err, responsestore.ErrNotFound) {
						t.Fatalf("read returned %v, want missing response", err)
					}

					return
				}

				const expectedInput = `[{"type":"message","role":"user","content":"native"}]`
				matchesOrigin := record.UpstreamID == "resp-provider" && record.Provider == "codex"
				matchesOutput := string(record.Output) == nativeStoredResponse
				matchesInput := string(record.Input) == expectedInput
				if err != nil || !matchesOrigin || !matchesOutput || !matchesInput ||
					record.Instructions != "Keep the answer short." {
					t.Fatalf("unexpected saved native response: %v, %v", record, err)
				}

				retrieve := httptest.NewRequest(http.MethodGet, "/v1/responses/"+localID, nil)
				retrieve.Header.Set("Authorization", "Bearer fixture")
				retrieve = retrieve.WithContext(
					context.WithValue(retrieve.Context(), ingressLabelKey{}, "cursor"),
				)
				saved := httptest.NewRecorder()
				srv.mux.ServeHTTP(saved, retrieve)
				if saved.Code != http.StatusOK || saved.Body.String() != nativeStoredResponse {
					t.Fatalf("cross-listener retrieval returned %d", saved.Code)
				}
			},
		)
	}
}

func TestNativeResponseStoragePreservesStreaming(t *testing.T) {
	const delta = "event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","delta":"first"}` + "\n\n"
	const terminal = "event: response.completed\n" +
		`data: {"type":"response.completed","response":` + nativeStoredResponse + "}\n\n"
	finish := make(chan struct{})
	upstream := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, delta)
			_ = http.NewResponseController(w).Flush()
			select {
			case <-finish:
				_, _ = io.WriteString(w, terminal)
			case <-r.Context().Done():
			}
		}),
	)
	t.Cleanup(upstream.Close)

	srv := savedNativeResponsesServer(t, upstream.URL)
	listener := httptest.NewServer(srv.mux)
	t.Cleanup(listener.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	template := nativeSavedResponseRequest(t, true, "")
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		listener.URL+"/v1/responses",
		template.Body,
	)
	if err != nil {
		t.Fatal(err)
	}

	req.Header = template.Header
	response, err := listener.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	reader := bufio.NewReader(response.Body)
	first := make([]byte, len(delta))
	if _, err := io.ReadFull(reader, first); err != nil || string(first) != delta {
		t.Fatalf("first event before upstream completion: %q, %v", first, err)
	}

	close(finish)
	last, err := io.ReadAll(reader)
	if err != nil || string(last) != terminal {
		t.Fatalf("completed event changed: %q, %v", last, err)
	}

	id := response.Header.Get(storedResponseHeader)
	record, err := srv.deps.Responses.Read(t.Context(), id, clock.Now())
	if err != nil || record.UpstreamID != "resp-provider" {
		t.Fatalf("streaming response was not saved: %v", err)
	}
}

type nativeStorageProbeWriter struct {
	*httptest.ResponseRecorder
	onWrite func()
}

func (writer nativeStorageProbeWriter) Write(data []byte) (int, error) {
	writer.onWrite()

	return writer.ResponseRecorder.Write(data)
}

func TestNativeResponseStorageBeforeInterruptedEOF(t *testing.T) {
	const terminal = "event: response.completed\n" +
		`data: {"type":"response.completed","response":` + nativeStoredResponse + "}\n"
	for _, test := range []struct {
		name       string
		frame      string
		compressed bool
		atWrite    bool
		afterCopy  bool
	}{
		{name: "completed event", frame: terminal + "\n", atWrite: true, afterCopy: true},
		{name: "unterminated event", frame: terminal},
		{
			name:       "completed compressed event",
			frame:      terminal + "\n",
			compressed: true,
			afterCopy:  true,
		},
		{name: "unterminated compressed event", frame: terminal, compressed: true},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				ctx := t.Context()
				database := responsestore.Store{Dir: t.TempDir()}
				srv := &Server{
					deps:  Deps{Responses: database},
					log:   slog.New(slog.DiscardHandler),
					token: "fixture",
				}
				recorder := httptest.NewRecorder()
				var beforeWrite error
				writer := nativeStorageProbeWriter{
					ResponseRecorder: recorder,
					onWrite: func() {
						id := recorder.Header().Get(storedResponseHeader)
						_, beforeWrite = database.Read(ctx, id, clock.Now())
					},
				}
				headers := http.Header{"Content-Type": {"text/plain"}}
				wire := []byte(test.frame)
				if test.compressed {
					headers.Set("Content-Encoding", "zstd")
					wire = zstdEncodeNativeResponseBody(t, wire)
				}

				response := &http.Response{
					StatusCode: http.StatusOK,
					Header:     headers,
					Body: io.NopCloser(
						io.MultiReader(bytes.NewReader(wire), iotest.ErrReader(context.Canceled)),
					),
				}
				resolved := resolver.ResolvedRequest{
					Provider:  resolver.ProviderCodex,
					Responses: new(openai.ResponsesRequest),
				}
				srv.copyNativeResponses(
					ctx,
					writer,
					provider.NativeResponse{HTTP: response, Stream: true},
					nil,
					resolved,
				)
				if !bytes.Equal(recorder.Body.Bytes(), wire) {
					t.Fatal("the native stream bytes changed")
				}

				record, afterCopy := database.Read(
					ctx,
					recorder.Header().Get(storedResponseHeader),
					clock.Now(),
				)
				assertNativeResponseAvailability(t, "before write", beforeWrite, test.atWrite)
				assertNativeResponseAvailability(t, "after cancellation", afterCopy, test.afterCopy)
				if test.afterCopy && string(record.Output) != nativeStoredResponse {
					t.Fatal("the saved response differed from the completed event")
				}
			},
		)
	}
}

func assertNativeResponseAvailability(t *testing.T, phase string, err error, available bool) {
	t.Helper()
	if available {
		if err != nil {
			t.Errorf("response read %s: %v, want a saved response", phase, err)
		}

		return
	}

	if !errors.Is(err, responsestore.ErrNotFound) {
		t.Errorf("response read %s: %v, want a missing response", phase, err)
	}
}

func savedNativeResponsesServer(t *testing.T, upstreamURL string) *Server {
	t.Helper()
	srv := newNativeResponsesServer(t, upstreamURL, &nativeRawRefreshAuth{})
	srv.token = "fixture"
	srv.deps.Responses = responsestore.Store{Dir: t.TempDir()}

	return srv
}

func nativeSavedResponseRequest(t *testing.T, stream bool, store string) *http.Request {
	t.Helper()
	body := `{"model":"gpt-native","input":"native","instructions":"Keep the answer short."`
	if stream {
		body += `,"stream":true`
	}

	if store != "" {
		body += `,"store":` + store
	}

	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body+"}"))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer fixture")
	request.Header.Set(codex.CodexTurnMetadataHeader, nativeTurnMetadata(t))

	return request
}
