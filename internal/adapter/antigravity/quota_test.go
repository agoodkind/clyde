package antigravity_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
)

type usageTransport func(*http.Request) (*http.Response, error)

func (fn usageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()

	return fn(req)
}

func scopedQuotaAuth(t *testing.T) *authprofile.ScopedAuth {
	t.Helper()
	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
			"antigravity": func(id authprofile.ProfileID) (authprofile.TokenSource, error) {
				if id == "missing" {
					return nil, errors.New("missing credential")
				}

				return authprofile.TokenSourceFunc(func(context.Context) (string, error) {
					return string(id), nil
				}), nil
			},
		},
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			11436: {"antigravity": {"first"}},
			11437: {"antigravity": {"second"}},
			11438: {"antigravity": {"missing"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	return dispatcher.ProviderAuth("antigravity")
}

func TestGeminiAccountQuota(t *testing.T) {
	now := time.Date(2026, 12, 22, 5, 28, 8, 0, time.UTC)
	token := "first"
	calls := 0
	const summary = `{"groups":[
        {"buckets":[{"bucketId":"3p-weekly","remainingFraction":1}]},
        {"buckets":[
            {"bucketId":"gemini-weekly","remainingFraction":0.053817887,"resetTime":"2026-12-25T05:05:15Z"},
            {"bucketId":"gemini-5h","remainingFraction":0.96867245,"resetTime":"2026-12-22T08:54:17Z"}
        ]}]}`
	reply := summary
	transport := usageTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		var body struct {
			Project string `json:"project"`
		}
		if req.Method != http.MethodPost ||
			req.URL.Path != "/v1internal:retrieveUserQuotaSummary" ||
			req.Header.Get("Authorization") != "Bearer "+token ||
			json.NewDecoder(req.Body).Decode(&body) != nil ||
			body.Project != "project" {
			t.Fatal("wrong quota request, project or credential")
		}

		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(reply)),
		}, nil
	})
	backend, err := antigravity.NewProvider(provider.Deps{
		Config: config.AdapterConfig{
			Antigravity: config.AdapterAntigravity{
				BaseURL:       "https://example.invalid",
				Project:       "project",
				ClientVersion: "1.0.0",
			},
		},
		Auth:       scopedQuotaAuth(t),
		HTTPClient: &http.Client{Transport: transport},
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	for range 2 {
		got, readErr := backend.ReadUsage(authprofile.WithIngressPort(t.Context(), 11436))
		if readErr != nil || len(got.Windows) != 2 {
			t.Fatalf("snapshot = %+v, error = %v", got, readErr)
		}

		week, hours := got.Windows[0], got.Windows[1]
		if week.Duration != 7*24*time.Hour || hours.Duration != 5*time.Hour ||
			week.UsedPercent < 94.61 || week.UsedPercent > 94.62 ||
			hours.UsedPercent < 3.13 || hours.UsedPercent > 3.14 ||
			week.ResetsAt == nil || week.ResetsAt.Unix() != 1798175115 ||
			hours.ResetsAt == nil || hours.ResetsAt.Unix() != 1797929657 {
			t.Fatalf("wrong windows: %+v", got.Windows)
		}
	}

	token = "second"
	reply = `{"groups":[{"buckets":[{"bucketId":"gemini-weekly","remainingFraction":0}]}]}`
	got, err := backend.ReadUsage(authprofile.WithIngressPort(t.Context(), 11437))
	if err != nil || len(got.Windows) != 1 || got.Windows[0].UsedPercent != 100 ||
		got.Windows[0].ResetsAt != nil || calls != 2 {
		t.Fatalf("second account = %+v, calls = %d, error = %v", got, calls, err)
	}

	missing := authprofile.WithIngressPort(t.Context(), 11438)
	if _, err := backend.ReadUsage(missing); err == nil || calls != 2 {
		t.Fatal("missing credentials must reject the read before querying Google")
	}

	token = "default"

	for _, reply = range []string{
		`{"groups":[]}`,
		`{"groups":[{"buckets":[{"bucketId":"gemini-5h"}]}]}`,
		`{"groups":[{"buckets":[{"bucketId":"gemini-5h","remainingFraction":1.1}]}]}`,
		`{"groups":[{"buckets":[{"bucketId":"gemini-5h","remainingFraction":0,"resetTime":"2020-01-01T00:00:00Z"}]}]}`,
	} {
		if _, err := backend.ReadUsage(t.Context()); err == nil {
			t.Fatalf("accepted invalid quota: %s", reply)
		}
	}

	if calls != 6 {
		t.Fatalf("the reader cached a failure: %d attempts, want 6", calls)
	}
}

func TestGeminiQuotaUsesIdleCacheWindowWhenNoGenerationsRan(t *testing.T) {
	now := time.Date(2026, 12, 22, 5, 28, 8, 0, time.UTC)
	calls := 0
	const summary = `{"groups":[{"buckets":[{"bucketId":"gemini-5h","remainingFraction":0.9,"resetTime":"2026-12-22T10:28:08Z"}]}]}`

	transport := usageTransport(func(*http.Request) (*http.Response, error) {
		calls++

		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(summary)),
		}, nil
	})
	backend, err := antigravity.NewProvider(provider.Deps{
		Config: config.AdapterConfig{
			Antigravity: config.AdapterAntigravity{
				BaseURL:       "https://example.invalid",
				Project:       "project",
				ClientVersion: "1.0.0",
			},
		},
		Auth:       scopedQuotaAuth(t),
		HTTPClient: &http.Client{Transport: transport},
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := authprofile.WithIngressPort(t.Context(), 11436)
	if _, err := backend.ReadUsage(ctx); err != nil {
		t.Fatal(err)
	}

	// Ten minutes later while still idle, the cached entry must still be reused.
	now = now.Add(10 * time.Minute)
	if _, err := backend.ReadUsage(ctx); err != nil {
		t.Fatal(err)
	}

	if calls != 1 {
		t.Fatalf("idle quota polls after 10m = %d, want 1", calls)
	}

	// Past the 25-minute idle ceiling (15m base + 10m max jitter), a refresh must happen.
	now = now.Add(16 * time.Minute)
	if _, err := backend.ReadUsage(ctx); err != nil {
		t.Fatal(err)
	}

	if calls != 2 {
		t.Fatalf("idle quota polls after 26m = %d, want 2", calls)
	}
}
