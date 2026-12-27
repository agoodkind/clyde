package anthropic

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

func TestDoInjectsNativeOAuthShapeAndDecodesBrotliResponse(t *testing.T) {
	var capturedBody []byte

	srv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var err error
			capturedBody, err = io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read request body: %v", err)
				w.WriteHeader(http.StatusInternalServerError)

				return
			}

			var compressed bytes.Buffer
			bw := brotli.NewWriter(&compressed)
			_, _ = bw.Write(
				[]byte(
					`{"id":"msg_br_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}]}`,
				),
			)
			_ = bw.Close()

			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "br")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(compressed.Bytes())
		}),
	)
	t.Cleanup(srv.Close)

	client := New(
		srv.Client(),
		&staticToken{},
		Config{
			MessagesURL:           srv.URL + "/v1/messages",
			OAuthAnthropicVersion: "2023-06-01",
			UserAgent:             "claude-cli/2.1.358 (external, cli)",
			SystemPromptPrefix:    "You are Claude Code, Anthropic's official CLI for Claude.",
			CCVersion:             "2.1.358",
			CCEntrypoint:          "cli",
			CaptureStore:          seedTestWireBaseline(t),
		},
	)

	var req Request
	req.Model = "claude-haiku-5-5"
	req.MaxTokens = 32
	req.System = "Caller system instruction."
	req.Messages = []Message{
		{Role: "user", Content: []ContentBlock{{Type: "text", Text: "ping"}}},
	}

	resp, err := client.Do(WithRequestID(t.Context(), "req-native-1"), req)
	if err != nil {
		t.Fatalf("Do() err = %v", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if enc := resp.Header.Get("Content-Encoding"); enc != "" {
		t.Fatalf("Content-Encoding = %q, want empty after brotli decode", enc)
	}

	rawResp, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read decoded response: %v", err)
	}

	if !strings.Contains(string(rawResp), `"msg_br_1"`) {
		t.Fatalf("decoded response = %q, want msg_br_1 JSON", string(rawResp))
	}

	var sent struct {
		System   []SystemBlock    `json:"system"`
		Metadata *RequestMetadata `json:"metadata"`
	}
	if err := json.Unmarshal(capturedBody, &sent); err != nil {
		t.Fatalf("unmarshal captured body: %v", err)
	}

	if len(sent.System) != 3 {
		t.Fatalf("len(system) = %d, want 3 (billing, prefix, caller)", len(sent.System))
	}

	if !strings.HasPrefix(sent.System[0].Text, billingHeaderLinePrefix) {
		t.Fatalf("system[0] = %q, want billing header prefix", sent.System[0].Text)
	}

	if sent.System[1].Text != "You are Claude Code, Anthropic's official CLI for Claude." {
		t.Fatalf("system[1] = %q, want configured SystemPromptPrefix", sent.System[1].Text)
	}

	if sent.System[2].Text != "Caller system instruction." {
		t.Fatalf("system[2] = %q, want preserved caller system", sent.System[2].Text)
	}

	if sent.Metadata == nil ||
		!strings.Contains(sent.Metadata.UserID, `"session_id":"req-native-1"`) {
		t.Fatalf("metadata = %+v, want user_id with session_id req-native-1", sent.Metadata)
	}
}

func TestApplyNativeOAuthShapePreservesExistingBillingAndMetadata(t *testing.T) {
	client := New(
		http.DefaultClient,
		&staticToken{},
		Config{
			UserAgent:          "claude-cli/2.1.358 (external, cli)",
			SystemPromptPrefix: "You are Claude Code, Anthropic's official CLI for Claude.",
			CCVersion:          "2.1.358",
			CCEntrypoint:       "cli",
		},
	)

	var req Request
	req.SystemBlocks = []SystemBlock{
		{
			Type:         "text",
			Text:         "x-anthropic-billing-header: cc_version=2.1.358.aaa; cc_entrypoint=cli; cch=12345;",
			CacheControl: nil,
		},
		{
			Type:         "text",
			Text:         "You are Claude Code, Anthropic's official CLI for Claude.",
			CacheControl: nil,
		},
	}
	req.Metadata = &RequestMetadata{UserID: `{"session_id":"caller-session"}`}

	var flavor WireFlavor
	flavor.UserAgent = "claude-cli/2.1.358 (external, cli)"
	client.applyNativeOAuthShape(t.Context(), &req, flavor)

	if len(req.SystemBlocks) != 2 {
		t.Fatalf("len(SystemBlocks) = %d, want 2 without duplication", len(req.SystemBlocks))
	}

	if req.Metadata.UserID != `{"session_id":"caller-session"}` {
		t.Fatalf("Metadata.UserID = %q, want preserved caller metadata", req.Metadata.UserID)
	}
}

func TestDecodeResponseBodyZstd(t *testing.T) {
	var compressed bytes.Buffer
	zw, err := zstd.NewWriter(&compressed)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}

	_, _ = zw.Write([]byte(`{"ok":true}`))
	_ = zw.Close()

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Encoding": []string{"zstd"},
			"Content-Length":   []string{"99"},
		},
		Body:          io.NopCloser(bytes.NewReader(compressed.Bytes())),
		ContentLength: 99,
	}

	decodeResponseBody(resp)
	defer func() { _ = resp.Body.Close() }()

	if resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding = %q, want empty", resp.Header.Get("Content-Encoding"))
	}

	if resp.Header.Get("Content-Length") != "" || resp.ContentLength != -1 {
		t.Fatalf(
			"Content-Length = %q / %d, want cleared / -1",
			resp.Header.Get("Content-Length"),
			resp.ContentLength,
		)
	}

	decoded, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read decoded zstd: %v", err)
	}

	if string(decoded) != `{"ok":true}` {
		t.Fatalf("decoded = %q, want {\"ok\":true}", string(decoded))
	}
}
