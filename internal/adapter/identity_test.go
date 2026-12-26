package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/clitransport"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/replay"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

type identityDriver struct {
	fixtureCLIDriver

	key string
}

func (d *identityDriver) Execute(
	ctx context.Context,
	request resolver.ResolvedRequest,
	writer provider.EventWriter,
) (provider.Result, error) {
	d.key = request.ConversationKey()

	return d.fixtureCLIDriver.Execute(ctx, request, writer)
}

func identityServer(t *testing.T) (*Server, *identityDriver) {
	t.Helper()
	cfg := baseConfig()
	cfg.Codex.Transport = config.AdapterTransportCLI
	srv := newRoutingAdapter(t, cfg, "http://localhost")
	srv.deps.ReplyStore = testReplyStore(t)
	backend, err := srv.providerRegistry.Lookup(resolver.ProviderCodex)
	if err != nil {
		t.Fatal(err)
	}

	driver := new(identityDriver)
	cli, ok := backend.(clitransport.Driver)
	if !ok {
		t.Fatalf("expected CLI driver, got %T", backend)
	}

	driver.Driver = cli
	driver.input = make(chan json.RawMessage, 1)
	srv.providerRegistry.Register(driver)

	return srv, driver
}

func TestCursorChatUsesOnlyVerifiedReplayIdentity(t *testing.T) {
	srv, driver := identityServer(t)
	send := func(reply string) (string, string) {
		t.Helper()
		body := `{"model":"gpt-future","messages":[{"role":"user","content":"hi"}`
		if reply != "" {
			encoded, err := json.Marshal(reply)
			if err != nil {
				t.Fatal(err)
			}

			body += `,{"role":"assistant","content":` + string(
				encoded,
			) + `},{"role":"user","content":"next"}`
		}

		ctx := context.WithValue(t.Context(), ingressLabelKey{}, "cursor")
		req := httptest.NewRequestWithContext(
			ctx,
			http.MethodPost,
			"/v1/chat/completions",
			strings.NewReader(body+"]}"),
		)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		var response openai.ChatResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &response) != nil ||
			len(response.Choices) != 1 {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}

		var text string
		if err := json.Unmarshal(response.Choices[0].Message.Content, &text); err != nil {
			t.Fatal(err)
		}

		return driver.key, text
	}

	first, reply := send("")
	visible, ref, found := replay.StripReference(reply)
	if !found || first == "" {
		t.Fatal("first turn needs a replay identity")
	}

	same, _ := send(reply)
	if same != first {
		t.Fatalf("verified continuation changed %q to %q", first, same)
	}

	forged := ref

	forged.ReplyID = replay.NewID()
	for _, input := range []string{"", "edited" + reply, visible + forged.Marker()} {
		key, _ := send(input)
		if key == "" || key == first {
			t.Fatalf("unverified request reused %q", key)
		}
	}
}

func TestResponsesConversationIdentity(t *testing.T) {
	srv, driver := identityServer(t)

	for _, tc := range []struct{ listener, header, want string }{
		{"cursor", "", ""},
		{"openai", "", ""},
		{"cursor", "X-Cursor-Conversation-Id", "cursor:chat"},
		{"openai", "Thread-Id", "native:responses:thread:chat"},
		{"cursor", "Session-Id", "native:responses:thread:chat"},
	} {
		ctx := context.WithValue(t.Context(), ingressLabelKey{}, tc.listener)
		req := httptest.NewRequestWithContext(
			ctx,
			http.MethodPost,
			"/v1/responses",
			strings.NewReader(`{"model":"gpt-future","input":"hello"}`),
		)
		if tc.header != "" {
			req.Header.Set(tc.header, "chat")
		}

		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || driver.key != tc.want {
			t.Fatalf(
				"%s %s: status %d key %q, want %q",
				tc.listener,
				tc.header,
				rec.Code,
				driver.key,
				tc.want,
			)
		}

		select {
		case <-driver.input:
		default:
			t.Fatal("request bypassed the registered CLI driver")
		}
	}
}
