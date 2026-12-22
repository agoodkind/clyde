package antigravity_test

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/antigravity"
)

func newLoopbackTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}

	server := httptest.NewUnstartedServer(handler)
	if server.Listener != nil {
		_ = server.Listener.Close()
	}

	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	return server
}

func TestEnsureProjectReturnsOverrideWithoutHTTPCalls(t *testing.T) {
	var hits atomic.Int32
	server := newLoopbackTestServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}),
	)

	project, err := antigravity.EnsureProject(
		t.Context(),
		"fixture-token",
		antigravity.OnboardOptions{
			HTTPClient: server.Client(),
			BaseURL:    server.URL,
			Override:   "explicit-project",
		},
	)
	if err != nil {
		t.Fatalf("EnsureProject override: %v", err)
	}

	if project != "explicit-project" || hits.Load() != 0 {
		t.Fatalf("project=%q hits=%d, want explicit-project and 0 hits", project, hits.Load())
	}
}

func TestEnsureProjectReturnsExistingLoadCodeAssistProject(t *testing.T) {
	server := newLoopbackTestServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1internal:loadCodeAssist" {
				t.Fatalf("unexpected path %q", r.URL.Path)
			}

			if r.Header.Get("User-Agent") == "" {
				t.Error("loadCodeAssist omitted User-Agent header")
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"cloudaicompanionProject":"existing-proj","currentTier":{"id":"standard-tier"}}`,
				),
			)
		}),
	)

	project, err := antigravity.EnsureProject(
		t.Context(),
		"fixture-token",
		antigravity.OnboardOptions{
			HTTPClient: server.Client(),
			BaseURL:    server.URL,
		},
	)
	if err != nil {
		t.Fatalf("EnsureProject existing: %v", err)
	}

	if project != "existing-proj" {
		t.Fatalf("project = %q, want existing-proj", project)
	}
}

func TestEnsureProjectPollsOnboardUserUntilDone(t *testing.T) {
	var onboardCalls atomic.Int32
	server := newLoopbackTestServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("User-Agent") == "" {
				t.Errorf("%s omitted User-Agent header", r.URL.Path)
			}

			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1internal:loadCodeAssist":
				_, _ = w.Write(
					[]byte(
						`{"allowedTiers":[{"id":"legacy-tier"},{"id":"free-tier","isDefault":true}]}`,
					),
				)
			case "/v1internal:onboardUser":
				var body struct {
					TierID string `json:"tierId"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatalf("decode onboard request: %v", err)
				}

				if body.TierID != "free-tier" {
					t.Fatalf("tierId = %q, want free-tier", body.TierID)
				}

				if onboardCalls.Add(1) == 1 {
					_, _ = w.Write([]byte(`{"done":false}`))

					return
				}

				_, _ = w.Write(
					[]byte(
						`{"done":true,"response":{"cloudaicompanionProject":{"id":"provisioned-proj"}}}`,
					),
				)
			default:
				t.Fatalf("unexpected path %q", r.URL.Path)
			}
		}),
	)

	project, err := antigravity.EnsureProject(
		t.Context(),
		"fixture-token",
		antigravity.OnboardOptions{
			HTTPClient:      server.Client(),
			BaseURL:         server.URL,
			PollInterval:    time.Millisecond,
			MaxPollAttempts: 3,
		},
	)
	if err != nil {
		t.Fatalf("EnsureProject onboard: %v", err)
	}

	if project != "provisioned-proj" || onboardCalls.Load() != 2 {
		t.Fatalf(
			"project=%q calls=%d, want provisioned-proj and 2 calls",
			project,
			onboardCalls.Load(),
		)
	}
}
