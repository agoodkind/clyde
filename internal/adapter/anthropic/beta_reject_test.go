package anthropic

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestParseRejectedBetaFlags(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "single json beta",
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"Unexpected value(s) ` +
				"`evaluate-safeguards-2026-11-21-grffcm`" +
				` for the ` + "`anthropic-beta`" + ` header. Please consult our documentation."}}`,
			want: []string{"evaluate-safeguards-2026-11-21-grffcm"},
		},
		{
			name: "multiple json betas",
			body: `{"error":{"message":"Unexpected value(s) ` +
				"`beta-one`, `beta-two`" +
				` for the ` + "`anthropic-beta`" + ` header."}}`,
			want: []string{"beta-one", "beta-two"},
		},
		{
			name: "nested json error string",
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"{\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"Unexpected value(s) ` +
				"`evaluate-safeguards-2026-11-21-grffcm`" +
				` for the ` + "`anthropic-beta`" + ` header.\"}}"}}`,
			want: []string{"evaluate-safeguards-2026-11-21-grffcm"},
		},
		{
			name: "unrelated 400 error",
			body: `{"error":{"message":"max_tokens must be positive"}}`,
			want: nil,
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()

				got := parseRejectedBetaFlags([]byte(tc.body))
				if !slices.Equal(got, tc.want) {
					t.Fatalf("parseRejectedBetaFlags() = %v, want %v", got, tc.want)
				}
			},
		)
	}
}

func TestClientMessagesRetriesWithoutRejectedBetaAndRemembersFlag(t *testing.T) {
	t.Parallel()

	const rejectedFlag = "claude-code-20250219"

	var seenBetas []string
	srv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			beta := r.Header.Get("Anthropic-Beta")
			seenBetas = append(seenBetas, beta)
			if strings.Contains(beta, rejectedFlag) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write(
					[]byte(
						`{"type":"error","error":{"type":"invalid_request_error","message":"Unexpected value(s) ` +
							"`" + rejectedFlag + "`" +
							` for the ` + "`anthropic-beta`" + ` header."}}`,
					),
				)

				return
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(
				[]byte(
					`{"id":"msg_ok","type":"message","role":"assistant","content":[],"model":"claude-haiku-5-5","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
				),
			)
		}),
	)
	defer srv.Close()

	client := New(
		srv.Client(),
		&staticToken{},
		Config{
			MessagesURL:           srv.URL + "/v1/messages",
			OAuthAnthropicVersion: "2023-06-01",
			CaptureStore:          seedTestWireBaseline(t),
		},
	)

	req := Request{
		Model:     "claude-haiku-5-5",
		MaxTokens: 32,
		Messages: []Message{
			{Role: "user", Content: []ContentBlock{{Type: "text", Text: "hi"}}},
		},
		FeatureVector: testWireFlavorFeatureVector("claude-haiku-5-5"),
	}

	resp, err := client.do(context.Background(), req)
	if err != nil {
		t.Fatalf("first do() error = %v", err)
	}

	_ = resp.Body.Close()

	if len(seenBetas) != 2 {
		t.Fatalf(
			"expected 2 upstream attempts (400 then retry), got %d: %v",
			len(seenBetas),
			seenBetas,
		)
	}

	if strings.Contains(seenBetas[1], rejectedFlag) {
		t.Fatalf("retry still included rejected beta: %q", seenBetas[1])
	}

	if !strings.Contains(seenBetas[1], "oauth-2025-04-20") {
		t.Fatalf("retry dropped non-rejected beta: %q", seenBetas[1])
	}

	resp2, err := client.do(context.Background(), req)
	if err != nil {
		t.Fatalf("second do() error = %v", err)
	}

	_ = resp2.Body.Close()

	if len(seenBetas) != 3 {
		t.Fatalf("expected second do() to succeed in 1 attempt, got total %d", len(seenBetas))
	}

	if strings.Contains(seenBetas[2], rejectedFlag) {
		t.Fatalf("second do() still included rejected beta: %q", seenBetas[2])
	}
}

func TestClientCountTokensRetriesWithoutRejectedBeta(t *testing.T) {
	t.Parallel()

	const rejectedFlag = "claude-code-20250219"

	var seenBetas []string
	srv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			beta := r.Header.Get("Anthropic-Beta")
			seenBetas = append(seenBetas, beta)
			if strings.Contains(beta, rejectedFlag) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write(
					[]byte(
						`{"type":"error","error":{"type":"invalid_request_error","message":"Unexpected value(s) ` +
							"`" + rejectedFlag + "`" +
							` for the ` + "`anthropic-beta`" + ` header."}}`,
					),
				)

				return
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"input_tokens":19}`))
		}),
	)
	defer srv.Close()

	client := New(
		srv.Client(),
		&staticToken{},
		Config{
			MessagesURL:           srv.URL + "/v1/messages",
			OAuthAnthropicVersion: "2023-06-01",
			CaptureStore:          seedTestWireBaseline(t),
		},
	)

	tokens, status, err := client.CountTokens(
		context.Background(),
		[]byte(`{"model":"claude-haiku-5-5","messages":[{"role":"user","content":"hi"}]}`),
	)
	if err != nil {
		t.Fatalf("CountTokens() error = %v", err)
	}

	if status != http.StatusOK || tokens != 19 {
		t.Fatalf("CountTokens() = (%d, %d), want (19, 200)", tokens, status)
	}

	if len(seenBetas) != 2 {
		t.Fatalf("expected 2 CountTokens attempts, got %d: %v", len(seenBetas), seenBetas)
	}

	if strings.Contains(seenBetas[1], rejectedFlag) {
		t.Fatalf("CountTokens retry still included rejected beta: %q", seenBetas[1])
	}
}

func TestOutboundBetaStripsSafeguardsBetaWithoutSafeguardsBody(t *testing.T) {
	t.Parallel()

	cli := &Client{
		http:         &http.Client{},
		oauth:        &staticToken{},
		flavorLoader: newWireFlavorsLoader(),
		cfg: Config{
			MessagesURL:           "https://REDACTED-UPSTREAM/v1/messages",
			OAuthAnthropicVersion: "2023-06-01",
		},
	}

	flavor := WireFlavor{
		Slug:             "test-safeguards-gating",
		UserAgent:        "claude-cli/2.1.358 (external, cli)",
		AnthropicVersion: "2023-06-01",
		AnthropicBeta:    "oauth-2025-04-20,evaluate-safeguards-2026-11-21-grffcm,claude-code-20250219",
	}

	httpReqNoSafeguards, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		cli.cfg.MessagesURL,
		http.NoBody,
	)
	if err != nil {
		t.Fatal(err)
	}

	cli.applyMessagesHeaders(
		httpReqNoSafeguards,
		Request{Model: "claude-haiku-5-5"},
		"tok",
		flavor,
		0,
	)
	if got := httpReqNoSafeguards.Header.Get("Anthropic-Beta"); strings.Contains(
		got,
		"evaluate-safeguards-",
	) {
		t.Fatalf("expected evaluate-safeguards beta stripped when Safeguards is empty, got %q", got)
	}

	httpReqWithSafeguards, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		cli.cfg.MessagesURL,
		http.NoBody,
	)
	if err != nil {
		t.Fatal(err)
	}

	cli.applyMessagesHeaders(
		httpReqWithSafeguards,
		Request{Model: "claude-opus-5-6", Safeguards: Safeguards(`{"mode":"strict"}`)},
		"tok",
		flavor,
		0,
	)
	if got := httpReqWithSafeguards.Header.Get("Anthropic-Beta"); !strings.Contains(
		got,
		"evaluate-safeguards-2026-11-21-grffcm",
	) {
		t.Fatalf("expected evaluate-safeguards beta preserved when Safeguards is set, got %q", got)
	}
}
