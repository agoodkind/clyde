package adapter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/clitransport"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

type fixtureCLIDriver struct {
	clitransport.Driver
	input chan json.RawMessage
}

func (d fixtureCLIDriver) Execute(
	_ context.Context,
	req resolver.ResolvedRequest,
	w provider.EventWriter,
) (provider.Result, error) {
	if req.Responses != nil {
		d.input <- req.Responses.Input
	}

	var result provider.Result
	result.FinishReason = "stop"
	result.Usage = openai.Usage{
		PromptTokens:     17,
		CompletionTokens: 7,
		TotalTokens:      24,
		PromptTokensDetails: &openai.PromptTokensDetails{
			CachedTokens:     9,
			CacheWriteTokens: new(2),
		},
		CompletionTokensDetails: &openai.CompletionTokensDetails{ReasoningTokens: 3},
	}

	return result, w.WriteEvent(render.TextDelta{Text: "cli:" + req.Model})
}

func TestCodexCLIDispatch(t *testing.T) {
	cfg := baseConfig()
	cfg.Codex.Transport = config.AdapterTransportCLI
	cfg.Codex.CLI.Binary = "clyde-test-missing-codex"
	upstream := newLoopbackHTTPServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("CLI request contacted the direct backend at %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}),
	)
	srv := newRoutingAdapter(t, cfg, upstream.URL)
	openAIURL, cursorURL := startRoutingListeners(t, srv)
	backend, err := srv.providerRegistry.Lookup(resolver.ProviderCodex)
	if err != nil {
		t.Fatal(err)
	}

	driver, ok := backend.(clitransport.Driver)
	if !ok {
		t.Fatalf("Codex registered %T, want CLI driver", backend)
	}

	if srv.cliCapabilitiesFor(backend.ID()) == nil {
		t.Fatal("missing CLI capabilities")
	}

	const nativeInput = `[{"type":"reasoning","id":"rs_1","encrypted_content":"opaque"},{"type":"message","role":"user","content":"hello"}]`

	for _, listener := range []struct {
		name, url    string
		missingLogin int
	}{
		{"openai", openAIURL, http.StatusUnauthorized},
		{"cursor", cursorURL, http.StatusBadRequest},
	} {
		for _, route := range []struct {
			name, path, payload string
			send                func(*testing.T, string, string) conformanceResponse
		}{
			{
				"chat",
				"/v1/chat/completions",
				`"messages":[{"role":"user","content":"hello"}]`,
				postConformance,
			},
			{"responses", "/v1/responses", `"input":"hello"`, postConformance},
			{"native", "/v1/responses", `"input":` + nativeInput, postNativeCodexResponses},
		} {
			for _, stream := range []bool{false, true} {
				t.Run(
					listener.name+"/"+route.name+"/stream="+strconv.FormatBool(stream),
					func(t *testing.T) {
						body := `{"model":"gpt-future",` + route.payload + `,"stream":` + strconv.FormatBool(
							stream,
						) + `}`
						url := listener.url + route.path
						srv.providerRegistry.Register(driver)
						failure := route.send(t, url, body)
						if failure.status != listener.missingLogin ||
							decodeErrorEnvelope(t, failure.body).Message == "" {
							t.Fatalf(
								"missing login: status %d, body %s",
								failure.status,
								failure.body,
							)
						}

						input := make(chan json.RawMessage, 1)
						srv.providerRegistry.Register(fixtureCLIDriver{
							Driver: driver,
							input:  input,
						})
						response := route.send(t, url, body)
						if response.status != http.StatusOK ||
							!strings.Contains(string(response.body), "cli:gpt-future") {
							t.Fatalf("status = %d, body = %s", response.status, response.body)
						}

						if listener.name == "cursor" && route.name == "chat" &&
							!strings.Contains(string(response.body), "clyde-replay:") {
							t.Fatal("Cursor chat reply did not include replay metadata")
						}

						if route.name == "native" &&
							(len(input) != 1 || string(<-input) != nativeInput) {
							t.Fatal("driver did not receive the original encrypted reasoning")
						}

						if route.name != "chat" || !stream || listener.name == "cursor" {
							for _, detail := range []string{
								`"reasoning_tokens":3`,
								`"cached_tokens":9`,
								`"cache_write_tokens":2`,
							} {
								if !strings.Contains(string(response.body), detail) {
									t.Fatalf("missing %s in %s", detail, response.body)
								}
							}
						}
					},
				)
			}
		}
	}
}

type testDispatch struct {
	dispatchContract
}

const testLoginFailure = "Provider login required"

func (testDispatch) Classify(err error) *adapterError {
	return adapterErrInvalidRequest(testLoginFailure, err)
}

// Replacing the classifier after startup verifies that both handlers use
// the registration for the selected backend.
func TestRegisteredErrorsOnChatAndResponses(t *testing.T) {
	cfg := baseConfig()
	cfg.Codex.Transport = config.AdapterTransportCLI
	srv := newRoutingAdapter(t, cfg, "http://localhost")
	route, err := srv.providerRegistry.LookupRoute(resolver.ProviderCodex)
	if err != nil {
		t.Fatal(err)
	}

	srv.registerBackend(t.Context(), route.Provider, testDispatch{dispatchContract: route.Dispatch})
	srv.providerRegistry.Register(route.Provider)

	for _, request := range []struct{ path, body string }{
		{
			"/v1/chat/completions",
			`{"model":"gpt-future","messages":[{"role":"user","content":"hello"}]}`,
		},
		{"/v1/responses", `{"model":"gpt-future","input":"hello"}`},
	} {
		status, envelope := serveOpenAIJSON(t, srv, request.path, "openai", request.body)
		if status != http.StatusBadRequest ||
			!strings.Contains(envelope.Error.Message, testLoginFailure) {
			t.Errorf("%s returned %d %s", request.path, status, envelope.Error.Message)
		}
	}
}

type nativeTestProvider struct {
	provider.Provider
	matches   int
	delivered bool
}

func (p *nativeTestProvider) MatchNativeResponses(header http.Header, _ []byte) (bool, bool) {
	p.matches++

	return header.Get("X-Test-Request") == "native", false
}

func (p *nativeTestProvider) ServeNativeResponses(
	_ context.Context,
	req provider.NativeRequest,
	deliver func(provider.NativeResponse) bool,
) error {
	reply := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(string(req.Wire))),
	}
	defer reply.Body.Close()
	p.delivered = deliver(provider.NativeResponse{HTTP: reply})

	return nil
}

func TestNativeResponsesUseResolvedRegistration(t *testing.T) {
	server := newRoutingAdapter(t, baseConfig(), "http://localhost")
	backend, err := server.providerRegistry.Lookup(resolver.ProviderAnthropic)
	if err != nil {
		t.Fatal(err)
	}

	native := &nativeTestProvider{Provider: backend}
	server.providerRegistry.Register(native)
	const body = `{"model":"claude-example","input":"hello","test_extension":42}`
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Test-Request", "native")
	recorder := httptest.NewRecorder()
	server.mux.ServeHTTP(recorder, request)
	if native.matches != 1 || !native.delivered || recorder.Body.String() != body {
		t.Fatalf("matches=%d delivered=%t body=%s", native.matches, native.delivered, recorder.Body)
	}
}
