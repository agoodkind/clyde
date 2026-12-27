package anthropic

import (
	"context"
	"encoding/json"
	"io"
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

func TestParseRejectedOptionalBodyField(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "thread extra inputs",
			body: `{"type":"error","error":{"type":"invalid_request_error","message":"thread: Extra inputs are not permitted"}}`,
			want: "thread",
		},
		{
			name: "data_flow extra inputs",
			body: `{"error":{"message":"data_flow: Extra inputs are not permitted"}}`,
			want: "data_flow",
		},
		{
			name: "thread invalid tag",
			body: `{"error":{"message":"thread: Input tag 'main' found using 'type' does not match any of the expected tags: 'create', 'continue'"}}`,
			want: "thread",
		},
		{
			name: "user messages field never matched",
			body: `{"error":{"message":"messages: Extra inputs are not permitted"}}`,
			want: "",
		},
		{
			name: "tools field never matched",
			body: `{"error":{"message":"tools: Extra inputs are not permitted"}}`,
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()

				if got := parseRejectedOptionalBodyField([]byte(tc.body)); got != tc.want {
					t.Fatalf("parseRejectedOptionalBodyField() = %q, want %q", got, tc.want)
				}
			},
		)
	}
}

func TestApplyWireHealingOmitsThreadWithoutMessageThreadsBeta(t *testing.T) {
	t.Parallel()

	cli := &Client{}
	reqWithoutBeta := Request{
		Model:  "claude-haiku-5-5",
		Thread: &Thread{Type: ThreadTypeCreate},
	}
	cli.applyWireHealingToRequest(
		context.Background(),
		&reqWithoutBeta,
		WireFlavor{
			Slug:          "flavor-no-threads",
			AnthropicBeta: "oauth-2025-04-20,context-management-2025-06-27",
		},
	)
	if reqWithoutBeta.Thread != nil {
		t.Fatalf(
			"expected Thread omitted when message-threads beta absent, got %+v",
			reqWithoutBeta.Thread,
		)
	}

	reqWithBeta := Request{
		Model:  "claude-haiku-5-5",
		Thread: &Thread{Type: ThreadTypeCreate},
	}
	cli.applyWireHealingToRequest(
		context.Background(),
		&reqWithBeta,
		WireFlavor{
			Slug:          "flavor-with-threads",
			AnthropicBeta: "oauth-2025-04-20,message-threads-2026-12-01",
		},
	)
	if reqWithBeta.Thread == nil {
		t.Fatalf("expected Thread preserved when message-threads beta present")
	}
}

func TestSelectInteractiveFlavorPrefersNonSideQueryForMainChat(t *testing.T) {
	t.Parallel()

	flavors := map[string]WireFlavor{
		"claude-code-interactive-side": {
			Slug:          "claude-code-interactive-side",
			CLIVersion:    "2.1.358",
			AnthropicBeta: "oauth-2025-04-20,claude-code-side-query-2026-09-29",
			FeatureVectors: []WireFlavorFeatureVector{
				{ModelID: "claude-opus-5-6", RequestClass: "main"},
			},
		},
		"claude-code-interactive-main": {
			Slug:          "claude-code-interactive-main",
			CLIVersion:    "2.1.337",
			AnthropicBeta: "oauth-2025-04-20,message-threads-2026-08-12",
			FeatureVectors: []WireFlavorFeatureVector{
				{ModelID: "claude-opus-5-6", RequestClass: "main"},
			},
		},
	}

	selection, err := selectInteractiveFlavor(
		flavors,
		WireFlavorFeatureVector{ModelID: "claude-haiku-5-5", RequestClass: "main"},
		nil,
	)
	if err != nil {
		t.Fatalf("selectInteractiveFlavor: %v", err)
	}

	if selection.slug != "claude-code-interactive-main" {
		t.Fatalf("selection.slug = %q, want claude-code-interactive-main", selection.slug)
	}
}

func TestClientHealsRejectedBodyFieldAndPersistsAcrossRestart(t *testing.T) {
	t.Parallel()

	var seenBodies []string
	srv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			seenBodies = append(seenBodies, string(raw))

			var payload map[string]json.RawMessage
			_ = json.Unmarshal(raw, &payload)
			if _, hasDataFlow := payload["data_flow"]; hasDataFlow {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write(
					[]byte(
						`{"type":"error","error":{"type":"invalid_request_error","message":"data_flow: Extra inputs are not permitted"}}`,
					),
				)

				return
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(
				[]byte(
					`{"id":"msg_healed","type":"message","role":"assistant","content":[],"model":"claude-haiku-5-5","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
				),
			)
		}),
	)
	defer srv.Close()

	store := seedTestWireBaseline(t)
	cfg := Config{
		MessagesURL:           srv.URL + "/v1/messages",
		OAuthAnthropicVersion: "2023-06-01",
		CaptureStore:          store,
	}

	complete := true
	makeReq := func() Request {
		return Request{
			Model:     "claude-haiku-5-5",
			MaxTokens: 32,
			Messages: []Message{
				{Role: "user", Content: []ContentBlock{{Type: "text", Text: "hi"}}},
			},
			DataFlow:      &DataFlow{Complete: &complete},
			FeatureVector: testWireFlavorFeatureVector("claude-haiku-5-5"),
		}
	}

	client1 := New(srv.Client(), &staticToken{}, cfg)
	resp1, err := client1.do(context.Background(), makeReq())
	if err != nil {
		t.Fatalf("client1.do() error = %v", err)
	}

	_ = resp1.Body.Close()

	if len(seenBodies) != 2 {
		t.Fatalf(
			"expected 2 attempts on first client (400 then healed retry), got %d",
			len(seenBodies),
		)
	}

	if strings.Contains(seenBodies[1], `"data_flow"`) {
		t.Fatalf("healed retry still contained data_flow: %s", seenBodies[1])
	}

	// Simulate a daemon restart with a fresh Client sharing state.db.
	client2 := New(srv.Client(), &staticToken{}, cfg)
	resp2, err := client2.do(context.Background(), makeReq())
	if err != nil {
		t.Fatalf("client2.do() error = %v", err)
	}

	_ = resp2.Body.Close()

	if len(seenBodies) != 3 {
		t.Fatalf(
			"expected fresh client after restart to succeed in 1 attempt, got total %d",
			len(seenBodies),
		)
	}

	if strings.Contains(seenBodies[2], `"data_flow"`) {
		t.Fatalf("post-restart request still contained data_flow: %s", seenBodies[2])
	}
}
