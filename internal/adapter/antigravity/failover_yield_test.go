package antigravity_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/cursor"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
)

func TestOpenStreamYieldsOn429WhenFallbackProfileAvailable(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	upstream := httptest.NewTLSServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1internal:loadCodeAssist":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(
					w,
					`{"currentTier":{"id":"fixture"},"cloudaicompanionProject":"test-project"}`,
				)
			case "/v1internal:streamGenerateContent":
				attempts.Add(1)
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(
					w,
					`{"error":{"code":429,"message":"quota reached","status":"RESOURCE_EXHAUSTED"}}`,
				)
			default:
				http.NotFound(w, r)
			}
		}),
	)
	defer upstream.Close()

	backend, err := antigravity.NewProvider(provider.Deps{
		Config: config.AdapterConfig{
			Antigravity: config.AdapterAntigravity{
				BaseURL:       upstream.URL,
				ClientVersion: antigravity.DefaultClientVersion,
			},
		},
		Auth: authprofile.TokenSourceFunc(func(context.Context) (string, error) {
			return "test-token", nil
		}),
		HTTPClient: upstream.Client(),
		Now:        func() time.Time { return time.Unix(1, 0) },
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	req := resolver.ResolvedRequest{
		Provider: resolver.ProviderAntigravity,
		Model:    "gemini-2.5-pro",
		Cursor:   cursor.Request{ConversationID: "conv-failover"},
		OpenAI: openai.ChatRequest{
			Model: "gemini-2.5-pro",
			Messages: []openai.ChatMessage{
				{Role: "user", Content: json.RawMessage(`"hello"`)},
			},
		},
	}

	var events streamRecorder
	ctx := authprofile.WithHasFallbackProfile(t.Context(), true)
	_, execErr := backend.Execute(ctx, req, &events)

	var upstreamErr *antigravity.UpstreamError
	if !errors.As(execErr, &upstreamErr) {
		t.Fatalf("Execute error = %v, want *UpstreamError", execErr)
	}

	if upstreamErr.Status != http.StatusTooManyRequests {
		t.Fatalf("UpstreamError.Status = %d, want 429", upstreamErr.Status)
	}

	if got := attempts.Load(); got != 1 {
		t.Fatalf("stream attempts = %d, want 1 when fallback profile is available", got)
	}
}

func TestProjectManagerReturnsTypedUpstreamErrorOnNon2xx(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewTLSServer(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(
				w,
				`{"error":{"code":401,"message":"invalid token","status":"UNAUTHENTICATED"}}`,
			)
		}),
	)
	defer upstream.Close()

	manager := antigravity.NewProjectManager(antigravity.ProjectManagerOptions{
		BaseURL:    upstream.URL,
		HTTPClient: upstream.Client(),
	})

	_, err := manager.Project(
		t.Context(),
		antigravity.Credential{
			AccessToken: "expired-token",
			Fingerprint: "fp-expired",
		},
	)

	var upstreamErr *antigravity.UpstreamError
	if !errors.As(err, &upstreamErr) {
		t.Fatalf("Project error = %v, want *UpstreamError", err)
	}

	if upstreamErr.Status != http.StatusUnauthorized {
		t.Fatalf("UpstreamError.Status = %d, want 401", upstreamErr.Status)
	}
}

type failingCredSource struct {
	err error
}

func (f failingCredSource) Read(context.Context) (antigravity.Credential, error) {
	return antigravity.Credential{}, f.err
}

func (failingCredSource) Source() string { return "clyde:missing" }

func TestAuthManagerWrapsMissingCredentialAsPermanentAuthRefreshError(t *testing.T) {
	t.Parallel()

	manager := antigravity.NewAuthManager(
		failingCredSource{err: errors.New("missing credentials")},
		antigravity.AuthManagerOptions{
			ClientID:     "client",
			ClientSecret: "secret",
		},
	)

	_, err := manager.Token(t.Context())

	var refreshErr *antigravity.AuthRefreshError
	if !errors.As(err, &refreshErr) || !refreshErr.Permanent {
		t.Fatalf("Token error = %v, want permanent *AuthRefreshError", err)
	}
}
