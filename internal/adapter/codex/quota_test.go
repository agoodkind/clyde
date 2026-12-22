package codex

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/authprofile"
)

type quotaTransport func(*http.Request) (*http.Response, error)

func (send quotaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return send(req)
}

func quotaProvider(send quotaTransport, now time.Time) *Provider {
	return NewProvider(
		provider.Deps{
			HTTPClient: &http.Client{Transport: send},
			Auth: authprofile.TokenSourceFunc(
				func(context.Context) (string, error) { return "fixture-token", nil },
			),
			Now: func() time.Time { return now },
		},
		ProviderOptions{AccountID: "fixture-account"},
	)
}

func TestCodexAccountQuota(t *testing.T) {
	now := time.Unix(1735682400, 0)
	send := func(reply string) quotaTransport {
		return func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet ||
				req.URL.String() != "https://chatgpt.com/backend-api/wham/usage" ||
				req.Header.Get(CodexOriginatorHeader) != CodexOriginatorValue {
				t.Fatal("unexpected quota request")
			}

			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(reply)),
			}, nil
		}
	}
	const weekly = `{"used_percent":52,"limit_window_seconds":604800,"reset_at":1735855200,"reset_after_seconds":1234}`
	const short = `{"used_percent":0,"limit_window_seconds":18000,"reset_after_seconds":300}`
	const prefix = `{"rate_limit":{"primary_window":`
	const middle = `,"secondary_window":`

	for _, test := range []struct {
		first, second string
	}{
		{weekly, short},
		{short, weekly},
	} {
		backend := quotaProvider(send(prefix+test.first+middle+test.second+"}}"), now)
		got, err := backend.ReadUsage(t.Context())
		if err != nil || len(got.Windows) != 2 {
			t.Fatalf("windows = %+v, error = %v", got.Windows, err)
		}

		for _, window := range got.Windows {
			wantUsed, wantReset := 52.0, time.Unix(1735855200, 0)
			if window.Duration == 5*time.Hour {
				wantUsed, wantReset = 0, now.Add(5*time.Minute)
			}

			if window.UsedPercent != wantUsed || window.ResetsAt == nil ||
				!window.ResetsAt.Equal(wantReset) {
				t.Fatalf("unexpected quota: %+v", window)
			}
		}
	}

	other := `{"used_percent":99,"limit_window_seconds":60}`
	got, err := quotaProvider(send(prefix+other+middle+weekly+"}}"), now).ReadUsage(t.Context())
	if err != nil || len(got.Windows) != 1 || got.Windows[0].Duration != 7*24*time.Hour {
		t.Fatalf("weekly-only reply = %+v, error = %v", got, err)
	}

	for _, invalid := range []string{
		"null",
		other,
		weekly + middle + weekly,
		weekly + "}} {",
		`{"limit_window_seconds":18000,"used_percent":10,"used_percent":20}`,
		`{"limit_window_seconds":18000,"used_percent":10,"reset_at":0,"reset_after_seconds":60}`,
		`{"limit_window_seconds":18000}`,
		`{"limit_window_seconds":18000,"used_percent":101}`,
		`{"limit_window_seconds":18000,"used_percent":2,"reset_at":10}`,
	} {
		backend := quotaProvider(send(prefix+invalid+"}}"), now)
		if _, err := backend.ReadUsage(t.Context()); err == nil {
			t.Fatalf("accepted invalid quota: %s", invalid)
		}
	}

	warning := `{"limit_window_seconds":18000,"used_percent":88,"reset_at":0,"reset_after_seconds":60}`
	notices, err := ProbeUsageWarnings(
		t.Context(),
		usageWarningProbeConfig{
			HTTPClient: &http.Client{Transport: send(prefix + warning + "}}")},
			BaseURL:    "https://chatgpt.com",
			Now:        func() time.Time { return now },
		},
	)
	if err != nil || len(notices) != 1 || !notices[0].ResetsAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("relative warning reset = %+v, %v", notices, err)
	}
}

func TestCodexQuotaRejectsRedirect(t *testing.T) {
	backend := quotaProvider(
		func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/backend-api/wham/usage" {
				t.Fatal("followed a redirect")
			}

			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": {"https://example.invalid/moved"}},
				Body:       http.NoBody,
			}, nil
		},
		time.Unix(100, 0),
	)
	var status *UpstreamStatusError
	_, err := backend.ReadUsage(t.Context())
	if !errors.As(err, &status) || status.Status != http.StatusTemporaryRedirect {
		t.Fatalf("expected a rejected redirect, got %v", err)
	}
}

func TestCodexQuotaUsesCurrentCredentialFile(t *testing.T) {
	now := time.Unix(1735682400, 0)
	file := writeAuthFileForTest(t, "{}")
	var expected string
	var calls int
	backend := quotaProvider(
		func(req *http.Request) (*http.Response, error) {
			calls++
			if req.Header.Get("Authorization") != "Bearer "+expected ||
				req.Header.Get("ChatGPT-Account-ID") != "account" {
				t.Fatal("quota read reused a credential from the previous file")
			}

			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(
					strings.NewReader(
						`{"rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":52}}}`,
					),
				),
			}, nil
		},
		now,
	)
	backend.auth = NewAuthManager(file, AuthManagerOptions{Now: func() time.Time { return now }})

	for _, lifetime := range []time.Duration{time.Hour, 2 * time.Hour} {
		expected = jwtWithExpiryForTest(t, now.Add(lifetime).Unix())
		contents := `{"tokens":{"account_id":"account","access_token":"` + expected + `"}}`
		if err := os.WriteFile(file, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := backend.ReadUsage(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := backend.ReadUsage(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled cache read: %v", err)
	}

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}

	if _, err := backend.ReadUsage(t.Context()); err == nil || calls != 2 {
		t.Fatalf(
			"expected two quota requests and a missing login error, got %d calls and %v",
			calls,
			err,
		)
	}
}

func TestCodexQuotaCaptureExcludesCredentials(t *testing.T) {
	store, path := openCodexCaptureStore(t)
	backend := quotaProvider(
		func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"X-Request-Id": {"fixture-token"}},
				Body: io.NopCloser(
					strings.NewReader(
						`{"email":"fixture-email","account_id":"fixture-account",
				"rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":52}}}`,
					),
				),
			}, nil
		},
		fixedCaptureNow(),
	)
	backend.captureStore = store
	if _, err := backend.ReadUsage(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	query, err := os.ReadFile("testdata/quota.sql")
	if err != nil {
		t.Fatal(err)
	}

	var payload string
	if err := db.QueryRowContext(t.Context(), string(query)).Scan(&payload); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(payload, "fixture-") || !strings.Contains(payload, `"used_percent":52`) {
		t.Fatal("expected only quota fields in the capture")
	}
}
