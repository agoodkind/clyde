package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/replay"
	"goodkind.io/clyde/internal/adapter/resolver"
)

const terminalOutput = "before\x1b[31mred\x1b[0m\n\x00after"

type terminalProvider struct {
	provider.Provider
}

func (terminalProvider) Execute(
	_ context.Context,
	_ resolver.ResolvedRequest,
	writer provider.EventWriter,
) (provider.Result, error) {
	return provider.Result{
		FinishReason: "stop",
	}, writer.WriteEvent(render.TextDelta{Text: terminalOutput})
}

func TestCollectedReplyPreservesTerminalOutput(t *testing.T) {
	codex := newRoutingAdapter(t, baseConfig(), "http://localhost")

	codex.deps.ReplyStore = testReplyStore(t)
	for _, route := range []struct {
		server *Server
		id     resolver.ProviderID
		model  string
	}{
		{codex, resolver.ProviderCodex, "gpt-future"},
		{
			newAntigravityRoutingServerAt(t, "http://localhost"),
			resolver.ProviderAntigravity,
			"gemini-fixture",
		},
	} {
		backend, err := route.server.providerRegistry.Lookup(route.id)
		if err != nil {
			t.Fatal(err)
		}

		route.server.providerRegistry.Register(terminalProvider{Provider: backend})

		for _, listener := range []string{"openai", "cursor"} {
			t.Run(
				route.model+"/"+listener,
				func(t *testing.T) {
					ctx := context.WithValue(t.Context(), ingressLabelKey{}, listener)
					body := `{"model":"` + route.model + `","messages":[{"role":"user","content":"show output"}]}`
					req := httptest.NewRequestWithContext(
						ctx,
						http.MethodPost,
						"/v1/chat/completions",
						strings.NewReader(body),
					)
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					route.server.mux.ServeHTTP(rec, req)
					var response ChatResponse
					if err := json.Unmarshal(
						rec.Body.Bytes(),
						&response,
					); err != nil || rec.Code != http.StatusOK ||
						len(response.Choices) != 1 {
						t.Fatalf(
							"expected a JSON completion, status=%d body=%q error=%v",
							rec.Code,
							rec.Body.String(),
							err,
						)
					}

					var text string
					if err := json.Unmarshal(
						response.Choices[0].Message.Content,
						&text,
					); err != nil {
						t.Fatal(err)
					}

					visible, _, marked := replay.StripReference(text)
					if visible != terminalOutput || marked != (listener == "cursor") {
						t.Fatalf("unexpected text %q or replay marker %t", visible, marked)
					}
				},
			)
		}
	}
}
