package adapter

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	adaptermodel "goodkind.io/clyde/internal/adapter/model"
	"goodkind.io/clyde/internal/adapter/modeldiscovery"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

func TestEmptyModelList(t *testing.T) {
	srv := newAntigravityRoutingServer(t, http.NotFoundHandler())

	for _, surface := range []string{"openai", "cursor"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req = req.WithContext(context.WithValue(req.Context(), ingressLabelKey{}, surface))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)

		var list ModelsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}

		if rec.Code != http.StatusOK || list.Object != "list" || list.Data == nil ||
			len(list.Data) != 0 {
			t.Fatalf("%s returned %d %s, want an empty array", surface, rec.Code, rec.Body)
		}
	}
}

func TestHandleModelsIncludesExplicitAntigravityCatalogEntries(t *testing.T) {
	var discoveryCalls atomic.Int32
	wire := newLoopbackHTTPServer(
		t,
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/v1internal:fetchAvailableModels" {
				discoveryCalls.Add(1)
			}

			_, _ = io.WriteString(writer, `{"models":{"gemini-available":{},"claude-test":{}}}`)
		}),
	)

	cfg := baseConfig()
	cfg.Antigravity = config.AdapterAntigravity{
		Enabled:       true,
		BaseURL:       wire.URL,
		ClientVersion: "1.2.3",
		ClientID:      "fixture-client",
		ClientSecret:  "fixture-secret",
		Project:       "fixture-project",
	}
	supportsTools := true
	supportsVision := true
	cfg.ModelProfiles["gemini-4-neon"] = config.AdapterModelProfile{
		Contexts: []config.AdapterModelProfileContext{
			{Name: "default", Tokens: 1_000_000},
		},
		MaxOutputTokens:  64_000,
		ReasoningEfforts: []config.AdapterReasoningEffort{"high"},
		DefaultEffort:    "high",
		SupportsTools:    &supportsTools,
		SupportsVision:   &supportsVision,
	}
	cfg.Models["clyde-gemini-4-neon-high"] = config.AdapterModelDeclaration{
		Provider:  config.AdapterModelProviderAntigravity,
		WireModel: "gemini-4-neon-high",
		Profile:   "gemini-4-neon",
		Advertise: true,
	}

	srv, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{
			GetAuth: func(id adapterresolver.ProviderID) adapterprovider.AuthLookup {
				if id == adapterresolver.ProviderAntigravity {
					return antigravityFixtureAuth{}
				}

				return nil
			},
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatal(err)
	}

	listed := listedModelIDs(t, srv)
	if !slices.Contains(listed, "clyde-gemini-4-neon-high") {
		t.Fatalf("listed = %v, want explicit Antigravity catalog entry", listed)
	}

	if calls := discoveryCalls.Load(); calls != 0 {
		t.Fatalf("fetchAvailableModels calls = %d, want 0", calls)
	}
}

func TestHandleModelsIncludesLegacyAndOpenAIContextFields(t *testing.T) {
	cfg := modelMatrixConfig()
	srv, err := New(
		context.Background(),
		cfg,
		config.LoggingConfig{},
		Deps{
			ScratchDir: func() string { return t.TempDir() },
		},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	resp := httptest.NewRecorder()
	srv.mux.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}

	var payload struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode models response: %v", err)
	}

	const alias = "clyde-opus-4.7-1m-medium-thinking"

	for _, model := range payload.Data {
		if model["id"] != alias {
			continue
		}

		for _, key := range []string{"context", "context_window", "context_length", "max_model_len"} {
			if got := int(model[key].(float64)); got != 1_000_000 {
				t.Fatalf("%s=%d want 1000000 in %v", key, got, model)
			}
		}

		return
	}

	t.Fatalf("model %q not found", alias)
}

func TestHandleModelsUsesAnthropicTransportLimit(t *testing.T) {
	cfg := nativeExactModelConfig()
	declaration := cfg.Models["native-canonical"]
	declaration.Advertise = true
	cfg.Models["native-canonical"] = declaration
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

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	resp := httptest.NewRecorder()
	srv.mux.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}

	var payload ModelsResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode models response: %v", err)
	}

	for _, entry := range payload.Data {
		if entry.ID != "native-canonical" {
			continue
		}

		for _, got := range []int{
			entry.Context,
			entry.ContextWindow,
			entry.ContextLength,
			entry.MaxModelLen,
			entry.ContextTokenLimit,
		} {
			if got != 350000 {
				t.Fatalf("Anthropic model context fields = %+v, want transport limit 350000", entry)
			}
		}

		return
	}

	t.Fatal("native-canonical not advertised")
}

func listedModelIDs(t *testing.T, srv *Server) []string {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	resp := httptest.NewRecorder()
	srv.mux.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}

	var payload ModelsResponse
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode models response: %v", err)
	}

	ids := make([]string, 0, len(payload.Data))
	for _, entry := range payload.Data {
		ids = append(ids, entry.ID)
	}

	return ids
}

func TestDiscoveredModelsStayListedAfterApplyConfig(t *testing.T) {
	srv, err := New(
		context.Background(),
		baseConfig(),
		config.LoggingConfig{},
		Deps{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if !srv.ModelDiscoveryEnabled() {
		t.Fatal("model discovery disabled with the Anthropic provider enabled")
	}

	srv.SetDiscoveredModels([]modeldiscovery.Model{
		{
			ID:               "claude-discovered-9",
			DisplayName:      "Claude Discovered 9",
			Line:             "sonnet",
			MaxInputTokens:   1_000_000,
			MaxOutputTokens:  64_000,
			Efforts:          []string{"high"},
			SupportsVision:   true,
			AdaptiveThinking: true,
		},
	})

	if err := srv.ApplyConfig(baseConfig()); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}

	listed := listedModelIDs(t, srv)

	for _, want := range []string{
		"claude-discovered-9",
		"claude-discovered-9[1m]",
		"claude-discovered-9-high",
	} {
		if !slices.Contains(listed, want) {
			t.Fatalf("listed = %v, want %q", listed, want)
		}
	}
}

func TestModelEntryFromResolvedIsBackendNeutral(t *testing.T) {
	entry := modelEntryFromResolved(adaptermodel.ResolvedAlias{
		Alias:     "clyde-gpt-5.4-1m-high",
		Backend:   BackendCodex,
		WireModel: "gpt-5.4",
		Context:   1_000_000,
	})

	if entry.ID != "clyde-gpt-5.4-1m-high" || entry.Backend != BackendCodex.String() {
		t.Fatalf("entry identity = %+v", entry)
	}

	if entry.Context != 1_000_000 || entry.ContextWindow != 1_000_000 ||
		entry.ContextLength != 1_000_000 ||
		entry.MaxModelLen != 1_000_000 {
		t.Fatalf("context fields = %+v", entry)
	}
}

func TestCodexCapabilityOverlayAppliesTransportAwareContextTruth(t *testing.T) {
	entry := modelEntryFromResolved(adaptermodel.ResolvedAlias{
		Alias:     "clyde-configured-codex-1m-high",
		Backend:   BackendCodex,
		WireModel: "configured-codex-model",
		Context:   1_000_000,
	})
	entry = adaptercodex.ApplyCapabilityReport(
		entry,
		adaptercodex.CapabilityReportForModel(
			adaptermodel.ResolvedAlias{
				Alias:     "clyde-configured-codex-1m-high",
				Backend:   BackendCodex,
				WireModel: "configured-codex-model",
				Context:   1_000_000,
				TransportLimits: map[config.AdapterModelTransport]int{
					config.AdapterModelTransportCodexHTTP: 333_000,
				},
			},
			adaptercodex.CapabilityMode{WebsocketEnabled: false},
		),
	)

	for _, got := range []int{
		entry.Context,
		entry.ContextWindow,
		entry.ContextLength,
		entry.MaxModelLen,
	} {
		if got != 333000 {
			t.Fatalf("observed context fields = %+v", entry)
		}
	}

	for _, got := range []int{
		entry.ContextTokenLimit,
		entry.ContextTokenLimitCamel,
		entry.ContextTokenLimitForMaxMode,
		entry.ContextTokenLimitForMaxModeCamel,
	} {
		if got != 333000 {
			t.Fatalf("effective safe fields = %+v", entry)
		}
	}
}

func TestModelCatalogFingerprintIsStableAcrossModelAndCapabilityOrder(t *testing.T) {
	models := []adaptermodel.ResolvedAlias{
		{
			Alias:           "clyde-codex-5.5-high",
			Backend:         BackendCodex,
			WireModel:       "gpt-5.5",
			Context:         200_000,
			MaxOutputTokens: 128_000,
			Efforts:         []string{EffortHigh, EffortMedium},
			Effort:          EffortHigh,
			SupportsTools:   true,
			Profile:         "codex-5.5",
		},
		{
			Alias:           "clyde-sonnet-4.6-medium-thinking",
			Backend:         BackendAnthropic,
			WireModel:       "claude-sonnet-4-6-20260415",
			Context:         200_000,
			MaxOutputTokens: 64_000,
			Efforts:         []string{EffortMedium},
			Effort:          EffortMedium,
			ThinkingModes:   []string{ThinkingEnabled, ThinkingDefault},
			Thinking:        ThinkingEnabled,
			SupportsTools:   true,
			SupportsVision:  true,
			Profile:         "sonnet-4.6",
		},
	}
	reordered := []adaptermodel.ResolvedAlias{
		{
			Alias:           "clyde-sonnet-4.6-medium-thinking",
			Backend:         BackendAnthropic,
			WireModel:       "claude-sonnet-4-6-20260415",
			Context:         200_000,
			MaxOutputTokens: 64_000,
			Efforts:         []string{EffortMedium},
			Effort:          EffortMedium,
			ThinkingModes:   []string{ThinkingDefault, ThinkingEnabled},
			Thinking:        ThinkingEnabled,
			SupportsTools:   true,
			SupportsVision:  true,
			Profile:         "sonnet-4.6",
		},
		{
			Alias:           "clyde-codex-5.5-high",
			Backend:         BackendCodex,
			WireModel:       "gpt-5.5",
			Context:         200_000,
			MaxOutputTokens: 128_000,
			Efforts:         []string{EffortMedium, EffortHigh},
			Effort:          EffortHigh,
			SupportsTools:   true,
			Profile:         "codex-5.5",
		},
	}

	if got, want := modelCatalogFingerprint(reordered), modelCatalogFingerprint(
		models,
	); got != want {
		t.Fatalf("fingerprint changed across order: got %s want %s", got, want)
	}
}

func TestModelCatalogFingerprintChangesWhenCatalogSemanticsChange(t *testing.T) {
	models := []adaptermodel.ResolvedAlias{
		{
			Alias:           "clyde-codex-5.5-high",
			Backend:         BackendCodex,
			WireModel:       "gpt-5.5",
			Context:         200_000,
			MaxOutputTokens: 128_000,
			Effort:          EffortHigh,
			SupportsTools:   true,
		},
	}
	changed := append([]adaptermodel.ResolvedAlias(nil), models...)
	changed[0].Context = 1_000_000

	if got, wantDifferent := modelCatalogFingerprint(changed), modelCatalogFingerprint(
		models,
	); got == wantDifferent {
		t.Fatalf("fingerprint did not change after catalog semantic changed: %s", got)
	}
}

func TestModelCatalogFingerprintChangesWhenEffortWireValuesChange(t *testing.T) {
	models := []adaptermodel.ResolvedAlias{
		{
			Alias:            "gpt-5.6-sol",
			Backend:          BackendCodex,
			WireModel:        "gpt-5.6-sol",
			Efforts:          []string{"max", "ultra"},
			EffortWireValues: map[string]string{"ultra": "max"},
		},
	}
	changed := append([]adaptermodel.ResolvedAlias(nil), models...)
	changed[0].EffortWireValues = map[string]string{"ultra": "xhigh"}

	if got, wantDifferent := modelCatalogFingerprint(changed), modelCatalogFingerprint(
		models,
	); got == wantDifferent {
		t.Fatalf("fingerprint did not change after effort wire mapping changed: %s", got)
	}
}

func TestModelCatalogFingerprintChangesWhenEffortWireModelsChange(t *testing.T) {
	models := []adaptermodel.ResolvedAlias{
		{
			Alias:         "gemini-4-neon",
			Backend:       BackendAntigravity,
			WireModel:     "gemini-4-neon-high",
			Efforts:       []string{"low", "high"},
			DefaultEffort: "high",
			EffortWireModels: map[string]string{
				"low":  "gemini-4-neon-low",
				"high": "gemini-4-neon-high",
			},
		},
	}
	changed := append([]adaptermodel.ResolvedAlias(nil), models...)
	changed[0].EffortWireModels = map[string]string{
		"low":  "gemini-4-neon-lite",
		"high": "gemini-4-neon-high",
	}

	if got, wantDifferent := modelCatalogFingerprint(changed), modelCatalogFingerprint(
		models,
	); got == wantDifferent {
		t.Fatalf("fingerprint did not change after effort wire model map changed: %s", got)
	}

	defaultChanged := append([]adaptermodel.ResolvedAlias(nil), models...)
	defaultChanged[0].DefaultEffort = "low"
	if got, wantDifferent := modelCatalogFingerprint(defaultChanged), modelCatalogFingerprint(
		models,
	); got == wantDifferent {
		t.Fatalf("fingerprint did not change after default effort changed: %s", got)
	}
}

func TestModelCatalogFingerprintEffortWireValuesAreUnambiguous(t *testing.T) {
	left := []adaptermodel.ResolvedAlias{
		{
			Alias:            "gpt-test",
			Backend:          BackendCodex,
			WireModel:        "gpt-test",
			EffortWireValues: map[string]string{"a": "b,c=d"},
		},
	}
	right := []adaptermodel.ResolvedAlias{
		{
			Alias:            "gpt-test",
			Backend:          BackendCodex,
			WireModel:        "gpt-test",
			EffortWireValues: map[string]string{"a": "b", "c": "d"},
		},
	}

	if got, wantDifferent := modelCatalogFingerprint(left), modelCatalogFingerprint(
		right,
	); got == wantDifferent {
		t.Fatalf("fingerprint collided for distinct effort wire maps: %s", got)
	}
}

func TestModelCatalogFingerprintIncludesTransportLimitsDeterministically(t *testing.T) {
	models := []adaptermodel.ResolvedAlias{
		{
			Alias:     "gpt-transport-limits",
			Backend:   BackendCodex,
			WireModel: "gpt-transport-limits",
			Context:   372_000,
			TransportLimits: map[config.AdapterModelTransport]int{
				config.AdapterModelTransportCodexHTTP:      272_000,
				config.AdapterModelTransportCodexWebsocket: 372_000,
			},
		},
	}
	equivalent := []adaptermodel.ResolvedAlias{
		{
			Alias:     "gpt-transport-limits",
			Backend:   BackendCodex,
			WireModel: "gpt-transport-limits",
			Context:   372_000,
			TransportLimits: map[config.AdapterModelTransport]int{
				config.AdapterModelTransportCodexWebsocket: 372_000,
				config.AdapterModelTransportCodexHTTP:      272_000,
			},
		},
	}
	changed := []adaptermodel.ResolvedAlias{
		{
			Alias:     "gpt-transport-limits",
			Backend:   BackendCodex,
			WireModel: "gpt-transport-limits",
			Context:   372_000,
			TransportLimits: map[config.AdapterModelTransport]int{
				config.AdapterModelTransportCodexHTTP:      271_000,
				config.AdapterModelTransportCodexWebsocket: 372_000,
			},
		},
	}

	want := modelCatalogFingerprint(models)
	if got := modelCatalogFingerprint(equivalent); got != want {
		t.Fatalf(
			"fingerprint changed across equivalent transport map order: got %s want %s",
			got,
			want,
		)
	}

	if got := modelCatalogFingerprint(changed); got == want {
		t.Fatalf("fingerprint did not change after transport limit changed: %s", got)
	}
}
