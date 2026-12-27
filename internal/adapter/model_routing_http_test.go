package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/anthropic"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

func TestAntigravityRoutesChatAndResponses(t *testing.T) {
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1internal:streamGenerateContent" ||
				r.URL.Query().Get("alt") != "sse" {
				t.Errorf("upstream URL = %s, want Gemini SSE", r.URL)
			}

			if r.Header.Get("Authorization") != "Bearer fixture-antigravity-token" {
				t.Error("upstream did not receive the fixture bearer")
			}

			_, _ = io.WriteString(
				w,
				"data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"fixture answer\"}]},"+
					"\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":1,"+
					"\"totalTokenCount\":4,\"thoughtsTokenCount\":0}}}\n\n",
			)
		}),
	)

	tests := []struct {
		name, path, body, terminal string
	}{
		{
			name:     "chat collect",
			path:     "/v1/chat/completions",
			body:     `{"model":"gemini-fixture","messages":[{"role":"user","content":"hello"}]}`,
			terminal: `"finish_reason":"stop"`,
		},
		{
			name:     "chat stream",
			path:     "/v1/chat/completions",
			body:     `{"model":"gemini-fixture","messages":[{"role":"user","content":"hello"}],"stream":true}`,
			terminal: "data: [DONE]",
		},
		{
			name:     "responses collect",
			path:     "/v1/responses",
			body:     `{"model":"gemini-fixture","input":"hello"}`,
			terminal: `"status":"completed"`,
		},
		{
			name:     "responses stream",
			path:     "/v1/responses",
			body:     `{"model":"gemini-fixture","input":"hello","stream":true}`,
			terminal: "event: response.completed",
		},
	}
	for _, test := range tests {
		t.Run(
			test.name,
			func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(test.body))
				req.Header.Set("Content-Type", "application/json")
				req = req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, "openai"))
				rec := httptest.NewRecorder()
				srv.mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK ||
					!strings.Contains(rec.Body.String(), "fixture answer") ||
					!strings.Contains(rec.Body.String(), test.terminal) {
					t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
				}
			},
		)
	}
}

func TestAntigravityCursorRateLimitBeforeStreaming(t *testing.T) {
	srv := newAntigravityRoutingServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(
				w,
				`{"error":{"code":429,"message":"fixture quota exhausted","status":"RESOURCE_EXHAUSTED"}}`,
			)
		}),
	)

	tests := []struct {
		path, body string
	}{
		{
			path: "/v1/chat/completions",
			body: `{"model":"gemini-fixture","messages":[{"role":"user","content":"hello"}],"stream":true}`,
		},
		{path: "/v1/responses", body: `{"model":"gemini-fixture","input":"hello","stream":true}`},
	}
	for _, test := range tests {
		t.Run(
			test.path,
			func(t *testing.T) {
				status, response := serveOpenAIJSON(t, srv, test.path, "cursor", test.body)
				if status != http.StatusBadRequest ||
					response.Error.Type != "invalid_request_error" ||
					response.Error.Code != "upstream_rate_limited" ||
					!strings.Contains(response.Error.Message, "fixture quota exhausted") {
					t.Fatalf("status = %d, error = %+v", status, response.Error)
				}
			},
		)
	}
}

func TestWildcardUnknownCapabilitiesReachAnthropicProviderPath(t *testing.T) {
	cfg := baseConfig()
	srv, err := New(
		context.Background(),
		cfg,
		config.LoggingConfig{},
		Deps{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Remove the live provider after construction so a request that clears
	// preflight terminates at the stable provider-selection boundary.
	srv.providerRegistry = adapterprovider.NewRegistry[dispatchContract]()

	tests := []struct {
		name string
		body string
	}{
		{
			name: "image",
			body: `{"model":"claude-future","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/image.png"}}]}]}`,
		},
		{
			name: "tools",
			body: `{"model":"claude-future","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`,
		},
		{
			name: "functions",
			body: `{"model":"claude-future","messages":[{"role":"user","content":"hello"}],"functions":[{"name":"lookup","parameters":{"type":"object"}}]}`,
		},
		{
			name: "tool choice",
			body: `{"model":"claude-future","messages":[{"role":"user","content":"hello"}],"tool_choice":"required"}`,
		},
	}
	for _, test := range tests {
		t.Run(
			test.name,
			func(t *testing.T) {
				status, response := serveOpenAIJSON(
					t,
					srv,
					"/v1/chat/completions",
					"openai",
					test.body,
				)
				if status != http.StatusServiceUnavailable ||
					response.Error.Type != "service_unavailable_error" {
					t.Fatalf(
						"status = %d, want documented 503 service_unavailable_error; response=%+v",
						status,
						response,
					)
				}

				if response.Error.Code != "upstream_unavailable" {
					t.Fatalf("error = %+v, want provider-path upstream_unavailable", response.Error)
				}
			},
		)
	}
}

func TestHTTPListenersPassTypedModelRoutingSurfaces(t *testing.T) {
	cfg := baseConfig()
	cfg.Codex.Enabled = true
	cfg.ModelRoutes = []config.AdapterModelRoute{
		modelRouteForTest(
			"surface-*",
			config.AdapterModelProviderAnthropic,
			config.AdapterIngressCursor,
		),
		modelRouteForTest(
			"surface-*",
			config.AdapterModelProviderCodex,
			config.AdapterIngressOpenAI,
		),
	}

	openAIListener := listenLoopback(t)
	cursorListener := listenLoopback(t)
	cfg.CursorIngressPort = listenerPort(t, cursorListener)
	srv, err := New(
		context.Background(),
		cfg,
		config.LoggingConfig{},
		Deps{ReplyStore: testReplyStore(t)},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Provider absence makes the selected provider visible through the stable
	// provider-specific error without starting any external provider traffic.
	srv.providerRegistry = adapterprovider.NewRegistry[dispatchContract]()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- srv.StartOnListeners(ctx, openAIListener, cursorListener)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case serveErr := <-done:
			if serveErr != nil {
				t.Errorf("StartOnListeners: %v", serveErr)
			}
		case <-time.After(3 * time.Second):
			t.Error("adapter listeners did not stop")
		}
	})

	tests := []struct {
		name        string
		baseURL     string
		path        string
		body        string
		wantMessage string
		wantStatus  int
	}{
		{
			name:        "Cursor chat listener",
			baseURL:     listenerURL(t, cursorListener),
			path:        "/v1/chat/completions",
			body:        `{"model":"surface-model","messages":[{"role":"user","content":"hello"}]}`,
			wantMessage: "anthropic backend is not enabled",
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "OpenAI chat listener",
			baseURL:     listenerURL(t, openAIListener),
			path:        "/v1/chat/completions",
			body:        `{"model":"surface-model","messages":[{"role":"user","content":"hello"}]}`,
			wantMessage: "codex backend is not enabled",
			wantStatus:  http.StatusServiceUnavailable,
		},
		{
			name:        "OpenAI legacy completions listener",
			baseURL:     listenerURL(t, openAIListener),
			path:        "/v1/completions",
			body:        `{"model":"surface-model","prompt":"hello"}`,
			wantMessage: "codex backend is not enabled",
			wantStatus:  http.StatusServiceUnavailable,
		},
	}
	for _, test := range tests {
		t.Run(
			test.name,
			func(t *testing.T) {
				status, response := postOpenAIJSON(t, test.baseURL+test.path, test.body)
				if status != test.wantStatus {
					t.Fatalf(
						"status = %d, want %d; response=%+v",
						status,
						test.wantStatus,
						response,
					)
				}

				if !strings.Contains(response.Error.Message, test.wantMessage) {
					t.Fatalf(
						"message = %q, want substring %q",
						response.Error.Message,
						test.wantMessage,
					)
				}
			},
		)
	}
}

func TestNativeAnthropicExactModelPreservesCanonicalResolution(t *testing.T) {
	cfg := nativeExactModelConfig()
	srv, err := New(
		context.Background(),
		cfg,
		config.LoggingConfig{},
		Deps{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var captured adapterresolver.ResolvedRequest
	var capturedFeatureVector anthropic.WireFlavorFeatureVector
	var capturedOutputConfig *anthropic.OutputConfig
	var capturedThinking *anthropic.Thinking
	var capturedSystem string
	backend := anthropic.NewProvider(
		adapterprovider.Deps{},
		anthropic.ProviderOptions{
			ExecutePrepared: func(
				_ context.Context,
				prepared anthropic.PreparedRequest,
				writer adapterprovider.EventWriter,
			) (
				adapterprovider.Result,
				error,
			) {
				if prepared.Resolved == nil {
					t.Fatal("prepared resolved request is nil")
				}

				captured = *prepared.Resolved
				capturedFeatureVector = prepared.Request.FeatureVector
				capturedOutputConfig = prepared.Request.OutputConfig
				capturedThinking = prepared.Request.Thinking
				capturedSystem = prepared.Request.System
				returnNativeAnthropicResponse(t, writer, prepared.Request.Model)

				return adapterprovider.Result{}, nil
			},
		},
	)
	srv.providerRegistry.Register(backend)

	req := httptest.NewRequest(
		http.MethodPost,
		"/v1/messages",
		strings.NewReader(
			`{"model":"native-exact","system":"native caller instructions","messages":[{"role":"user","content":"hello"}],"max_tokens":8000}`,
		),
	)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	if captured.Provider != adapterresolver.ProviderAnthropic ||
		captured.Family != "native-profile" ||
		captured.Model != "claude-native[large]" {
		t.Fatalf(
			"provider/profile/model = %q/%q/%q",
			captured.Provider,
			captured.Family,
			captured.Model,
		)
	}

	if captured.Effort != adapterresolver.Effort("future-tier") || captured.Thinking != "enabled" {
		t.Fatalf("effort/thinking = %q/%q", captured.Effort, captured.Thinking)
	}

	if captured.ThinkingBudgetTokens != 7000 {
		t.Fatalf("thinking budget = %d, want 7000", captured.ThinkingBudgetTokens)
	}

	if len(captured.Efforts) != 1 || captured.Efforts[0] != "future-tier" ||
		len(captured.ThinkingModes) != 1 ||
		captured.ThinkingModes[0] != "enabled" {
		t.Fatalf("efforts/thinking modes = %v/%v", captured.Efforts, captured.ThinkingModes)
	}

	if captured.Instructions != "native exact instructions" || captured.Alias != "native-exact" {
		t.Fatalf("instructions/alias = %q/%q", captured.Instructions, captured.Alias)
	}

	if captured.ContextBudget.InputTokens != 400000 || captured.MaxOutputTokens != 64000 {
		t.Fatalf(
			"context/output = %d/%d",
			captured.ContextBudget.InputTokens,
			captured.MaxOutputTokens,
		)
	}

	if captured.ToolsCapability == nil || !*captured.ToolsCapability ||
		captured.VisionCapability == nil ||
		*captured.VisionCapability {
		t.Fatalf(
			"tri-state tools/vision = %v/%v",
			captured.ToolsCapability,
			captured.VisionCapability,
		)
	}

	if !captured.SupportsTools || captured.SupportsVision {
		t.Fatalf(
			"legacy capability projections = %v/%v",
			captured.SupportsTools,
			captured.SupportsVision,
		)
	}

	if captured.TransportLimits[config.AdapterModelTransportAnthropic] != 350000 ||
		captured.WireProfile != "learned-native" {
		t.Fatalf(
			"transport limits/wire profile = %v/%q",
			captured.TransportLimits,
			captured.WireProfile,
		)
	}

	if capturedFeatureVector.WireProfile != "learned-native" {
		t.Fatalf(
			"native request wire profile = %q, want exact override",
			capturedFeatureVector.WireProfile,
		)
	}

	if capturedOutputConfig == nil || capturedOutputConfig.Effort != "future-tier" {
		t.Fatalf("native request output config = %+v, want resolved effort", capturedOutputConfig)
	}

	if capturedThinking == nil || capturedThinking.Type != "enabled" ||
		capturedThinking.BudgetTokens != 7000 {
		t.Fatalf("native request thinking = %+v, want configured enabled budget", capturedThinking)
	}

	if capturedSystem != "native exact instructions\n\nnative caller instructions" {
		t.Fatalf("native request system = %q, want exact instructions prepended", capturedSystem)
	}

	if captured.Pricing.InputPerMTok != 3 || captured.Pricing.OutputPerMTok != 15 {
		t.Fatalf("pricing = %+v", captured.Pricing)
	}

	if captured.OpenAI.Model != "native-exact" || captured.Cursor.OpenAI.Model != "native-exact" {
		t.Fatalf(
			"native request projection lost requested model: OpenAI=%q Cursor=%q",
			captured.OpenAI.Model,
			captured.Cursor.OpenAI.Model,
		)
	}
}

func TestNativeAnthropicWildcardPreservesEffortBytes(t *testing.T) {
	cfg := baseConfig()
	srv, err := New(
		context.Background(),
		cfg,
		config.LoggingConfig{},
		Deps{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var capturedResolvedEffort adapterresolver.Effort
	var capturedOutputEffort string
	backend := anthropic.NewProvider(
		adapterprovider.Deps{},
		anthropic.ProviderOptions{
			ExecutePrepared: func(
				_ context.Context,
				prepared anthropic.PreparedRequest,
				writer adapterprovider.EventWriter,
			) (
				adapterprovider.Result,
				error,
			) {
				if prepared.Resolved == nil {
					t.Fatal("prepared resolved request is nil")
				}

				capturedResolvedEffort = prepared.Resolved.Effort
				if prepared.Request.OutputConfig != nil {
					capturedOutputEffort = prepared.Request.OutputConfig.Effort
				}

				returnNativeAnthropicResponse(t, writer, prepared.Request.Model)

				return adapterprovider.Result{}, nil
			},
		},
	)
	srv.providerRegistry.Register(backend)

	req := httptest.NewRequest(
		http.MethodPost,
		"/v1/messages",
		strings.NewReader(
			`{"model":"claude-future","messages":[{"role":"user","content":"hello"}],"max_tokens":32,"output_config":{"effort":" future-tier "}}`,
		),
	)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	if capturedResolvedEffort != adapterresolver.Effort(" future-tier ") {
		t.Fatalf("resolved effort = %q, want literal whitespace", capturedResolvedEffort)
	}

	if capturedOutputEffort != " future-tier " {
		t.Fatalf("output_config.effort = %q, want literal whitespace", capturedOutputEffort)
	}
}

func TestNativeAnthropicExactModelFillsEmptyOutputConfig(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "empty output config",
			body: `{"model":"native-exact","messages":[{"role":"user","content":"hello"}],"max_tokens":8000,"output_config":{}}`,
		},
		{
			name: "populated output config",
			body: `{"model":"native-exact","messages":[{"role":"user","content":"hello"}],"max_tokens":8000,"output_config":{"effort":"future-tier"}}`,
		},
	}
	for _, test := range tests {
		t.Run(
			test.name,
			func(t *testing.T) {
				cfg := nativeExactModelConfig()
				srv, err := New(
					context.Background(),
					cfg,
					config.LoggingConfig{},
					Deps{},
					slog.New(slog.NewTextHandler(io.Discard, nil)),
				)
				if err != nil {
					t.Fatalf("New: %v", err)
				}

				var capturedOutputConfig *anthropic.OutputConfig
				backend := anthropic.NewProvider(
					adapterprovider.Deps{},
					anthropic.ProviderOptions{
						ExecutePrepared: func(
							_ context.Context,
							prepared anthropic.PreparedRequest,
							writer adapterprovider.EventWriter,
						) (
							adapterprovider.Result,
							error,
						) {
							capturedOutputConfig = prepared.Request.OutputConfig
							returnNativeAnthropicResponse(t, writer, prepared.Request.Model)

							return adapterprovider.Result{}, nil
						},
					},
				)
				srv.providerRegistry.Register(backend)

				req := httptest.NewRequest(
					http.MethodPost,
					"/v1/messages",
					strings.NewReader(test.body),
				)
				rec := httptest.NewRecorder()
				srv.mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
				}

				if capturedOutputConfig == nil || capturedOutputConfig.Effort != "future-tier" {
					t.Fatalf("OutputConfig = %+v, want resolved future-tier", capturedOutputConfig)
				}
			},
		)
	}
}

func TestNativeAnthropicExactModelRejectsWhitespaceEffort(t *testing.T) {
	cfg := nativeExactModelConfig()
	srv, err := New(
		context.Background(),
		cfg,
		config.LoggingConfig{},
		Deps{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	providerCalls := 0
	backend := anthropic.NewProvider(
		adapterprovider.Deps{},
		anthropic.ProviderOptions{
			ExecutePrepared: func(
				_ context.Context,
				_ anthropic.PreparedRequest,
				_ adapterprovider.EventWriter,
			) (
				adapterprovider.Result,
				error,
			) {
				providerCalls++
				return adapterprovider.Result{}, nil
			},
		},
	)
	srv.providerRegistry.Register(backend)

	req := httptest.NewRequest(
		http.MethodPost,
		"/v1/messages",
		strings.NewReader(
			`{"model":"native-canonical","messages":[{"role":"user","content":"hello"}],"max_tokens":32,"output_config":{"effort":" future-tier "}}`,
		),
	)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}

	var envelope anthropic.ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode Anthropic error envelope: %v; body=%s", err, rec.Body.String())
	}

	if envelope.Type != "error" || envelope.Error.Type != "invalid_request_error" {
		t.Fatalf("error envelope = %+v, want Anthropic invalid request", envelope)
	}

	if !strings.Contains(envelope.Error.Message, `effort " future-tier " not supported`) {
		t.Fatalf("error message = %q, want unsupported effort detail", envelope.Error.Message)
	}

	if providerCalls != 0 {
		t.Fatalf("provider calls = %d, want 0", providerCalls)
	}
}

func TestNativeAnthropicUnknownModelUsesModelNotFoundPath(t *testing.T) {
	cfg := baseConfig()
	srv, err := New(
		context.Background(),
		cfg,
		config.LoggingConfig{},
		Deps{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	providerCalls := 0
	backend := anthropic.NewProvider(
		adapterprovider.Deps{},
		anthropic.ProviderOptions{
			ExecutePrepared: func(
				_ context.Context,
				_ anthropic.PreparedRequest,
				_ adapterprovider.EventWriter,
			) (
				adapterprovider.Result,
				error,
			) {
				providerCalls++
				return adapterprovider.Result{}, nil
			},
		},
	)
	srv.providerRegistry.Register(backend)

	req := httptest.NewRequest(
		http.MethodPost,
		"/v1/messages",
		strings.NewReader(
			`{"model":"definitely-unknown","messages":[{"role":"user","content":"hello"}],"max_tokens":32}`,
		),
	)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}

	var envelope anthropic.ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode Anthropic error envelope: %v; body=%s", err, rec.Body.String())
	}

	if envelope.Type != "error" || envelope.Error.Type != "invalid_request_error" {
		t.Fatalf("error envelope = %+v, want Anthropic model-not-found shape", envelope)
	}

	if envelope.Error.Message != `model definitely-unknown does not resolve to a known backend` {
		t.Fatalf("error message = %q, want unknown model detail", envelope.Error.Message)
	}

	if providerCalls != 0 {
		t.Fatalf("provider calls = %d, want 0", providerCalls)
	}
}

func TestNativeAnthropicRejectsNonAnthropicResolution(t *testing.T) {
	cfg := baseConfig()
	cfg.Codex.Enabled = true
	cfg.ModelRoutes = []config.AdapterModelRoute{
		modelRouteForTest(
			"gpt-*",
			config.AdapterModelProviderCodex,
			config.AdapterIngressAnthropic,
		),
	}
	cfg.OpenAICompatPassthrough = config.AdapterOpenAICompatPassthrough{
		BaseURL: "http://localhost:5400/v1",
	}
	srv, err := New(
		context.Background(),
		cfg,
		config.LoggingConfig{},
		Deps{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	providerCalls := 0
	backend := anthropic.NewProvider(
		adapterprovider.Deps{},
		anthropic.ProviderOptions{
			ExecutePrepared: func(
				_ context.Context,
				_ anthropic.PreparedRequest,
				_ adapterprovider.EventWriter,
			) (
				adapterprovider.Result,
				error,
			) {
				providerCalls++
				return adapterprovider.Result{}, nil
			},
		},
	)
	srv.providerRegistry.Register(backend)

	for _, model := range []string{"gpt-native", "unclaimed-native"} {
		t.Run(
			model,
			func(t *testing.T) {
				req := httptest.NewRequest(
					http.MethodPost,
					"/v1/messages",
					strings.NewReader(
						`{"model":"`+model+`","messages":[{"role":"user","content":"hello"}],"max_tokens":32}`,
					),
				)
				rec := httptest.NewRecorder()
				srv.mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
				}

				if !strings.Contains(
					rec.Body.String(),
					"does not resolve to the anthropic backend",
				) {
					t.Fatalf("body = %s", rec.Body.String())
				}
			},
		)
	}

	if providerCalls != 0 {
		t.Fatalf("anthropic provider calls = %d, want 0", providerCalls)
	}
}

func serveOpenAIJSON(
	t *testing.T,
	srv *Server,
	path string,
	ingressLabel string,
	body string,
) (int, adapteropenai.ErrorResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, ingressLabel))
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	var response adapteropenai.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode error response: %v; body=%s", err, rec.Body.String())
	}

	return rec.Code, response
}

func postOpenAIJSON(t *testing.T, url string, body string) (int, adapteropenai.ErrorResponse) {
	t.Helper()
	req, err := http.NewRequestWithContext(
		context.Background(),
		http.MethodPost,
		url,
		bytes.NewBufferString(body),
	)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}

	defer func() { _ = resp.Body.Close() }()
	var response adapteropenai.ErrorResponse
	if err := json.NewDecoder(resp.Body).Decode(&response); err != nil {
		t.Fatalf("decode %s response: %v", url, err)
	}

	return resp.StatusCode, response
}

func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	return listener
}

func listenerPort(t *testing.T, listener net.Listener) int {
	t.Helper()
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address type = %T", listener.Addr())
	}

	return address.Port
}

func listenerURL(t *testing.T, listener net.Listener) string {
	t.Helper()
	return "http://" + listener.Addr().String()
}

func TestListenerURLUsesBoundLoopbackAddress(t *testing.T) {
	listener := listenLoopback(t)
	t.Cleanup(func() {
		_ = listener.Close()
	})

	got := listenerURL(t, listener)
	want := "http://" + listener.Addr().String()
	if got != want {
		t.Fatalf("listenerURL() = %q, want %q", got, want)
	}

	if !strings.HasPrefix(got, "http://[::1]:") {
		t.Fatalf("listenerURL() = %q, want explicit http://[::1]:<port> URL", got)
	}
}

func modelRouteForTest(
	pattern string,
	provider config.AdapterModelProvider,
	surfaces ...config.AdapterIngressSurface,
) config.AdapterModelRoute {
	return config.AdapterModelRoute{
		Match:            pattern,
		Surfaces:         surfaces,
		Provider:         provider,
		WireModelPolicy:  config.AdapterWireModelPolicyPreserve,
		CapabilityPolicy: config.AdapterWildcardCapabilityPolicyPassthrough,
	}
}

func nativeExactModelConfig() config.AdapterConfig {
	cfg := baseConfig()
	cfg.Anthropic.DefaultWireProfile = "learned-default"
	tools := true
	vision := false
	cfg.ModelProfiles["native-profile"] = config.AdapterModelProfile{
		Contexts: []config.AdapterModelProfileContext{
			{
				Name:       "large",
				Tokens:     400000,
				WireSuffix: "[large]",
				TransportLimits: []config.AdapterModelTransportLimit{
					{
						Transport: config.AdapterModelTransportAnthropic,
						Tokens:    350000,
					},
				},
			},
		},
		MaxOutputTokens:  64000,
		ReasoningEfforts: []config.AdapterReasoningEffort{"future-tier"},
		DefaultEffort:    "future-tier",
		SupportsTools:    &tools,
		SupportsVision:   &vision,
		ThinkingProfiles: map[string]config.AdapterModelThinkingProfile{
			"enabled": {Mode: config.AdapterThinkingModeEnabled, BudgetTokens: 7000},
		},
	}
	cfg.Models["native-canonical"] = config.AdapterModelDeclaration{
		Provider:     config.AdapterModelProviderAnthropic,
		WireModel:    "claude-native",
		Profile:      "native-profile",
		Instructions: "native exact instructions",
		Pricing:      config.AdapterModelPricing{InputPerMTok: 3, OutputPerMTok: 15},
		WireProfile:  "learned-native",
		Aliases: []config.AdapterModelAlias{
			{
				ID:              "native-exact",
				ReasoningEffort: "future-tier",
				Context:         "large",
				ThinkingProfile: "enabled",
			},
		},
	}

	return cfg
}

func returnNativeAnthropicResponse(t *testing.T, writer adapterprovider.EventWriter, model string) {
	t.Helper()
	nativeWriter, ok := writer.(*nativeAnthropicJSONWriter)
	if !ok {
		t.Fatalf("writer type = %T, want *nativeAnthropicJSONWriter", writer)
	}

	body := []byte(
		`{"id":"msg_native","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"` + model + `","stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`,
	)
	if err := nativeWriter.capture(
		http.Header{"Content-Type": {"application/json"}},
		body,
	); err != nil {
		t.Fatalf("capture: %v", err)
	}
}
