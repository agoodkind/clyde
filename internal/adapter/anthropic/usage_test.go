package anthropic_test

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

	"goodkind.io/clyde/internal/adapter/anthropic"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/quota"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/mitm/capture"
)

type usageTransport struct {
	token  string
	body   string
	status int
	calls  int
}

func (u *usageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u.calls++
	if req.URL.String() != "https://claude.invalid/api/oauth/usage" ||
		req.Method != http.MethodGet ||
		req.Header.Get("Authorization") != "Bearer "+u.token ||
		req.Header.Get("User-Agent") != "fixture-agent" ||
		req.Header.Get("Anthropic-Beta") != "test-beta" {
		return nil, errors.New("wrong Claude endpoint, credentials or identity")
	}

	return &http.Response{
		StatusCode: u.status,
		Body:       io.NopCloser(strings.NewReader(u.body)),
		Header: http.Header{
			"Content-Type": {"application/json"},
			"Request-Id":   {"echo-" + u.token},
			"Location":     {"https://other.invalid/redirect"},
		},
	}, nil
}

func (u *usageTransport) reader(store *capture.Store) *anthropic.Provider {
	return anthropic.NewProvider(
		provider.Deps{
			Config: config.AdapterConfig{
				Anthropic: config.AdapterAnthropic{
					OAuth: config.AdapterOAuth{
						MessagesURL:   "https://claude.invalid/v1/messages?query=discarded",
						AnthropicBeta: "test-beta",
					},
				},
				ClientIdentity: config.AdapterClientIdentity{UserAgent: "fixture-agent"},
			},
			HTTPClient: &http.Client{Transport: u},
			Auth: authprofile.TokenSourceFunc(func(context.Context) (string, error) {
				return u.token, nil
			}),
			Now: func() time.Time { return time.Unix(100, 0) },
		},
		anthropic.ProviderOptions{CaptureStore: store},
	)
}

func TestClaudeUsageCredentialRotation(t *testing.T) {
	transport := &usageTransport{
		token:  "fixture-first",
		body:   `{"five_hour":{"utilization":0,"utilization_precise":0.4}}`,
		status: http.StatusOK,
	}
	reader := transport.reader(nil)
	check := func(want float64) {
		t.Helper()
		got, err := reader.ReadUsage(t.Context())
		if err != nil || len(got.Windows) != 1 || got.Windows[0].UsedPercent != want {
			t.Fatalf("expected %.1f%% used, got %+v, %v", want, got, err)
		}
	}

	check(0)
	transport.token = "fixture-second"
	transport.body = `{"five_hour":{"utilization":100}}`
	check(100)
	check(100)

	if transport.calls != 2 {
		t.Fatalf("got %d requests, expected one per credential", transport.calls)
	}
}

func TestClaudeUsageRejectsInvalidReplies(t *testing.T) {
	transport := &usageTransport{token: "fixture-credential", status: http.StatusOK}

	reader := transport.reader(nil)
	for _, transport.body = range []string{
		`{"five_hour":null,"seven_day":null}`,
		`{"five_hour":{"utilization":20},"five_hour":{"utilization":60}}`,
		`{"seven_day":{"utilization":90,"utilization":1}}`,
		`{"seven_day":{"utilization":-1}}`,
		`{"five_hour":{"utilization":101}}`,
		`{"seven_day":{"resets_at":null}}`,
		`{"five_hour":{"utilization":1,"resets_at":"1970-01-01T00:01:30Z"}}`,
		`{"seven_day":{"utilization":2,"resets_at":"invalid"}}`,
		`{"seven_day_opus":{"utilization":7}}`,
	} {
		if _, err := reader.ReadUsage(t.Context()); err == nil {
			t.Fatalf("accepted invalid usage: %s", transport.body)
		}
	}

	for _, status := range []int{http.StatusUnauthorized, http.StatusFound} {
		transport.status = status
		before := transport.calls
		if _, err := reader.ReadUsage(t.Context()); err == nil || transport.calls != before+1 {
			t.Fatalf("expected a single failed request for HTTP %d", status)
		}
	}

	transport.status = http.StatusOK
	transport.body = `{"seven_day":{"utilization_precise":0.75}}`
	got, err := reader.ReadUsage(t.Context())
	if err != nil || len(got.Windows) != 1 || got.Windows[0].Duration != quota.Week ||
		got.Windows[0].UsedPercent != 0.75 {
		t.Fatalf("expected a successful retry after errors, got %+v, %v", got, err)
	}
}

func TestClaudeUsageCaptureRedaction(t *testing.T) {
	store, err := capture.Open(t.Context(), capture.Config{Dir: t.TempDir()}, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.StartWriter(t.Context()); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close(t.Context(), "test cleanup") })

	transport := &usageTransport{
		token:  "fixture-credential",
		status: http.StatusOK,
		body:   `{"five_hour":{"utilization":15},"echo":"fixture-credential"}`,
	}
	if _, err := transport.reader(store).ReadUsage(t.Context()); err != nil {
		t.Fatal(err)
	}

	path := store.CurrentSegmentPath()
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

	var request, response, id, body string
	if err := db.QueryRowContext(t.Context(), string(query)).Scan(
		&request,
		&response,
		&id,
		&body,
	); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(request+response+id+body, transport.token) ||
		strings.Contains(strings.ToLower(request), "authorization") ||
		!strings.Contains(body, "utilization") {
		t.Fatal("expected a redacted quota exchange with usage data")
	}
}
