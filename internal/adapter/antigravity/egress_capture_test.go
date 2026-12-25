package antigravity_test

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/mitm/capture"
)

func TestGenerationCaptureRedactsBearer(t *testing.T) {
	const token = "fixture-bearer-value"
	for _, test := range []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "stream",
			status: http.StatusOK,
			body:   "data: {\"text\":\"answer " + token + "\"}\n\n",
		},
		{
			name:   "rejection",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"message":"quota ` + token + `"}}`,
		},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				server := httptest.NewTLSServer(
					http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
						if request.Header.Get("Authorization") != "Bearer "+token {
							t.Error("upstream request did not receive the fixture bearer")
						}

						writer.Header().Set("X-Request-Id", "echo-"+token)
						writer.WriteHeader(test.status)
						_, _ = io.WriteString(writer, test.body)
					}),
				)
				defer server.Close()

				store, err := capture.Open(t.Context(), capture.Config{Dir: t.TempDir()}, nil)
				if err != nil {
					t.Fatal(err)
				}

				if err := store.StartWriter(t.Context()); err != nil {
					t.Fatal(err)
				}

				t.Cleanup(func() { _ = store.Close(t.Context(), "test cleanup") })

				client, err := antigravity.NewClient(antigravity.ClientOptions{
					BaseURL:    server.URL,
					HTTPClient: server.Client(),
					Capture:    store,
				})
				if err != nil {
					t.Fatal(err)
				}

				response, err := client.Stream(
					t.Context(),
					token,
					antigravity.CodeAssistEnvelope{Model: "gemini-test"},
					antigravity.CodeAssistHeaders("fixture-client"),
				)
				if test.status == http.StatusOK {
					if err != nil {
						t.Fatal(err)
					}

					raw, readErr := io.ReadAll(response.Body)
					if closeErr := response.Body.Close(); closeErr != nil {
						t.Fatal(closeErr)
					}

					if readErr != nil || string(raw) != test.body {
						t.Fatal("capture changed the streamed response")
					}
				} else {
					var upstream *antigravity.UpstreamError
					if !errors.As(err, &upstream) || upstream.Status != test.status {
						t.Fatalf("upstream rejection = %v, want status %d", err, test.status)
					}
				}

				segmentPath := store.CurrentSegmentPath()
				if err := store.Close(t.Context(), "test"); err != nil {
					t.Fatal(err)
				}

				assertCodeAssistCapture(
					t,
					segmentPath,
					token,
					test.status,
					"/v1internal:streamGenerateContent",
					"adapter.antigravity.egress",
				)
			},
		)
	}
}

func TestQuotaCaptureRedactsBearer(t *testing.T) {
	store, err := capture.Open(t.Context(), capture.Config{Dir: t.TempDir()}, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close(t.Context(), "test cleanup") })
	if err := store.StartWriter(t.Context()); err != nil {
		t.Fatal(err)
	}

	token, err := fixtureAuth{}.Token(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	transport := usageTransport(func(*http.Request) (*http.Response, error) {
		body := `{"echo":"` + token +
			`","groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.5}]}]}`

		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": {"application/json"}},
		}, nil
	})
	backend, err := antigravity.NewProvider(
		provider.Deps{
			Config: config.AdapterConfig{
				Antigravity: config.AdapterAntigravity{
					BaseURL:       "https://example.invalid",
					Project:       "project",
					ClientVersion: "1.0.0",
				},
			},
			Auth:       fixtureAuth{},
			HTTPClient: &http.Client{Transport: transport},
		},
		antigravity.WithCaptureStore(store),
	)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := backend.ReadUsage(t.Context()); err != nil {
		t.Fatal(err)
	}

	path := store.CurrentSegmentPath()
	if err := store.Close(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}

	assertCodeAssistCapture(
		t,
		path,
		token,
		http.StatusOK,
		"/v1internal:retrieveUserQuotaSummary",
		"adapter.antigravity.quota",
	)
}

func assertCodeAssistCapture(
	t *testing.T,
	path string,
	token string,
	wantStatus int,
	endpoint string,
	concern string,
) {
	t.Helper()

	db, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	query, err := os.ReadFile("testdata/exchange.sql")
	if err != nil {
		t.Fatal(err)
	}

	var status int
	var requestHeaders, responseHeaders, upstreamID, responseBody string
	err = db.QueryRowContext(t.Context(), string(query), endpoint, concern).Scan(
		&status,
		&requestHeaders,
		&responseHeaders,
		&upstreamID,
		&responseBody,
	)
	if err != nil {
		t.Fatal(err)
	}

	if status != wantStatus {
		t.Fatalf("captured status = %d, want %d", status, wantStatus)
	}

	for _, value := range []string{requestHeaders, responseHeaders, upstreamID, responseBody} {
		if strings.Contains(value, token) {
			t.Fatal("capture retained a raw bearer value")
		}
	}

	if strings.Contains(strings.ToLower(requestHeaders), "authorization") ||
		!strings.Contains(responseBody, "[REDACTED]") {
		t.Fatal("capture did not redact the Authorization header and response body echo")
	}
}

func TestGenerationCapturePreservesGzipHeaderAndDecodedBody(t *testing.T) {
	const token = "fixture-bearer-value"

	server := httptest.NewTLSServer(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Header.Get("Content-Encoding") != "gzip" {
				t.Errorf("Content-Encoding = %q, want gzip", request.Header.Get("Content-Encoding"))
			}

			writer.Header().Set("Content-Type", "text/event-stream")
			writer.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(writer, "data: {\"text\":\"ok\"}\n\n")
		}),
	)
	defer server.Close()

	store, err := capture.Open(t.Context(), capture.Config{Dir: t.TempDir()}, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.StartWriter(t.Context()); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close(t.Context(), "test cleanup") })

	client, err := antigravity.NewClient(antigravity.ClientOptions{
		BaseURL:    server.URL,
		HTTPClient: server.Client(),
		Capture:    store,
	})
	if err != nil {
		t.Fatal(err)
	}

	headers := antigravity.CodeAssistHeaders("antigravity/cli/1.6.4")
	headers.Set("Content-Encoding", "gzip")

	response, err := client.Stream(
		t.Context(),
		token,
		antigravity.CodeAssistEnvelope{Model: "gemini-4-neon-medium"},
		headers,
	)
	if err != nil {
		t.Fatal(err)
	}

	_, _ = io.ReadAll(response.Body)
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}

	segmentPath := store.CurrentSegmentPath()
	if err := store.Close(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite3", "file:"+segmentPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	query, err := os.ReadFile("testdata/request_capture.sql")
	if err != nil {
		t.Fatal(err)
	}

	var reqHeaders, reqBody string
	err = db.QueryRowContext(
		t.Context(),
		string(query),
		"/v1internal:streamGenerateContent",
		"adapter.antigravity.egress",
	).Scan(
		&reqHeaders,
		&reqBody,
	)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(reqHeaders, `"Content-Encoding":["gzip"]`) {
		t.Fatalf("req_headers = %s, want Content-Encoding gzip", reqHeaders)
	}

	if !strings.Contains(reqBody, `"model":"gemini-4-neon-medium"`) {
		t.Fatalf("req_body = %s, want decoded JSON body", reqBody)
	}
}
