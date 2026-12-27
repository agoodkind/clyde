package anthropic

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"goodkind.io/clyde/internal/mitm"
)

func TestSelectInteractiveFlavorSkipsNonMessagesPaths(t *testing.T) {
	flavors := map[string]WireFlavor{
		"claude-code-interactive-count": {
			Slug:          "claude-code-interactive-count",
			CLIVersion:    "2.1.999",
			RecordCount:   500,
			Paths:         []string{"/v1/messages/count_tokens"},
			AnthropicBeta: "oauth-2025-04-20,token-counting-2024-11-01",
			FeatureVectors: []WireFlavorFeatureVector{
				{ModelID: "claude-sonnet-5-6"},
			},
		},
		"claude-code-interactive-get": {
			Slug:        "claude-code-interactive-get",
			CLIVersion:  "2.1.999",
			RecordCount: 200,
			Paths:       []string{"/v1/messages/{id}"},
			FeatureVectors: []WireFlavorFeatureVector{
				{ModelID: "claude-sonnet-5-6"},
			},
		},
		"claude-code-interactive-chat": {
			Slug:          "claude-code-interactive-chat",
			CLIVersion:    "2.1.358",
			RecordCount:   10,
			Paths:         []string{"/v1/messages"},
			AnthropicBeta: "oauth-2025-04-20,message-threads-2026-08-12",
			FeatureVectors: []WireFlavorFeatureVector{
				{ModelID: "claude-sonnet-5-6"},
			},
		},
	}

	selection, err := selectInteractiveFlavor(
		flavors,
		WireFlavorFeatureVector{ModelID: "claude-sonnet-5-6"},
		map[string]string{"claude-sonnet-5-6": "sonnet"},
	)
	if err != nil {
		t.Fatalf("selectInteractiveFlavor() err = %v", err)
	}

	if selection.slug != "claude-code-interactive-chat" {
		t.Fatalf("selected slug = %q, want claude-code-interactive-chat", selection.slug)
	}
}

func TestDoHealsHTTP404MissingThreadStateWithThreadCreate(t *testing.T) {
	var seenThreads []*Thread

	srv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
				w.WriteHeader(http.StatusInternalServerError)

				return
			}

			var body struct {
				Thread *Thread `json:"thread"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("unmarshal body: %v", err)
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			seenThreads = append(seenThreads, body.Thread)

			if len(seenThreads) == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write(
					[]byte(
						`{"type":"error","error":{"type":"not_found_error","message":"No thread state was found for the requested previous_message_id. Replay the full conversation with thread: {\"type\": \"create\"} to start a new Thread."}}`,
					),
				)

				return
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(
				[]byte(
					`{"id":"msg_recreated","type":"message","role":"assistant","content":[{"type":"text","text":"pong2"}]}`,
				),
			)
		}),
	)
	t.Cleanup(srv.Close)

	store := seedBaselineStore(
		t,
		mitm.Snapshot{
			Upstream: mitm.Upstream{
				Name:        "claude-code",
				CapturedAt:  "2026-04-30T04:30:53Z",
				RecordCount: 1,
			},
			Flavors: []mitm.FlavorShape{
				testInteractiveFlavorShapeForModel(
					testDefaultFlavorSlug,
					"claude-sonnet-5-6",
					testStandardBetaHeader+",message-threads-2026-08-12",
				),
			},
		},
	)
	client := New(
		srv.Client(),
		&staticToken{},
		Config{
			MessagesURL:           srv.URL + "/v1/messages",
			OAuthAnthropicVersion: "2023-06-01",
			CaptureStore:          store,
		},
	)

	req := Request{
		Model:     "claude-sonnet-5-6",
		MaxTokens: 32,
		Messages: []Message{
			{Role: "user", Content: []ContentBlock{{Type: "text", Text: "turn 2"}}},
		},
		Thread: &Thread{
			Type:              ThreadTypeContinue,
			PreviousMessageID: "msg_missing_thread",
		},
		FeatureVector: testWireFlavorFeatureVector("claude-sonnet-5-6"),
	}

	resp, err := client.do(t.Context(), req)
	if err != nil {
		t.Fatalf("do() err = %v", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	if len(seenThreads) != 2 {
		t.Fatalf("attempt count = %d, want 2", len(seenThreads))
	}

	if seenThreads[0] == nil || seenThreads[0].Type != ThreadTypeContinue ||
		seenThreads[0].PreviousMessageID != "msg_missing_thread" {
		t.Fatalf("attempt 1 thread = %+v, want continue with msg_missing_thread", seenThreads[0])
	}

	if seenThreads[1] == nil || seenThreads[1].Type != ThreadTypeCreate ||
		seenThreads[1].PreviousMessageID != "" {
		t.Fatalf(
			"attempt 2 thread = %+v, want create with empty previous_message_id",
			seenThreads[1],
		)
	}
}
