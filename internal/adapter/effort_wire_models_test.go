package adapter

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

type capturedAntigravityRequest struct {
	Model   string `json:"model"`
	Request struct {
		GenerationConfig struct {
			MaxOutputTokens int `json:"maxOutputTokens"`
			ThinkingConfig  struct {
				ThinkingLevel json.RawMessage `json:"thinkingLevel"`
			} `json:"thinkingConfig"`
		} `json:"generationConfig"`
	} `json:"request"`
}

func TestEffortWireModelsRoutesChatAndResponsesOnBothListeners(t *testing.T) {
	var mu sync.Mutex
	var captured []capturedAntigravityRequest

	wire := newAntigravityTestUpstream(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read upstream body: %v", err)
			}

			var decoded capturedAntigravityRequest
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Errorf("decode upstream body: %v", err)
			}

			mu.Lock()
			captured = append(captured, decoded)
			mu.Unlock()

			_, _ = io.WriteString(
				w,
				"data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},"+
					"\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":3,\"candidatesTokenCount\":1,"+
					"\"totalTokenCount\":4,\"thoughtsTokenCount\":0}}}\n\n",
			)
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
		ReasoningEfforts: []config.AdapterReasoningEffort{"low", "medium", "high", "xhigh"},
		ReasoningEffortWireValues: map[config.AdapterReasoningEffort]config.AdapterReasoningEffort{
			"low":    "LOW",
			"medium": "MEDIUM",
			"high":   "HIGH",
			"xhigh":  "100",
		},
		DefaultEffort:  "medium",
		SupportsTools:  &supportsTools,
		SupportsVision: &supportsVision,
	}
	cfg.Models["gemini-4-neon"] = config.AdapterModelDeclaration{
		Provider:              config.AdapterModelProviderAntigravity,
		Profile:               "gemini-4-neon",
		EffortMaxOutputTokens: map[config.AdapterReasoningEffort]int{"xhigh": 16_000},
		DefaultEffort:         "high",
		Advertise:             true,
		EffortWireModels: map[config.AdapterReasoningEffort]string{
			"low":    "gemini-4-neon-low",
			"medium": "gemini-4-neon-medium",
			"high":   "gemini-4-neon-high",
			"xhigh":  "gemini-4-neon-xhigh",
		},
	}
	cfg.Models["gemini-4-neon-high"] = config.AdapterModelDeclaration{
		Provider:  config.AdapterModelProviderAntigravity,
		WireModel: "gemini-4-neon-high",
		Profile:   "gemini-4-neon",
	}

	srv, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{
			ReplyStore: testReplyStore(t),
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

	tests := []struct {
		name                string
		surface             string
		path                string
		body                string
		wantModel           string
		wantThinkingLevel   string
		wantMaxOutputTokens int
	}{
		{
			name:                "openai chat low",
			surface:             "openai",
			path:                "/v1/chat/completions",
			body:                `{"model":"gemini-4-neon","reasoning_effort":"low","messages":[{"role":"user","content":"hi"}]}`,
			wantModel:           "gemini-4-neon-low",
			wantThinkingLevel:   `"LOW"`,
			wantMaxOutputTokens: 64_000,
		},
		{
			name:                "cursor chat medium",
			surface:             "cursor",
			path:                "/v1/chat/completions",
			body:                `{"model":"gemini-4-neon","reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}]}`,
			wantModel:           "gemini-4-neon-medium",
			wantThinkingLevel:   `"MEDIUM"`,
			wantMaxOutputTokens: 64_000,
		},
		{
			name:                "openai chat default uses model override",
			surface:             "openai",
			path:                "/v1/chat/completions",
			body:                `{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}]}`,
			wantModel:           "gemini-4-neon-high",
			wantThinkingLevel:   `"HIGH"`,
			wantMaxOutputTokens: 64_000,
		},
		{
			name:                "openai responses low",
			surface:             "openai",
			path:                "/v1/responses",
			body:                `{"model":"gemini-4-neon","reasoning":{"effort":"low"},"input":"hi"}`,
			wantModel:           "gemini-4-neon-low",
			wantThinkingLevel:   `"LOW"`,
			wantMaxOutputTokens: 64_000,
		},
		{
			name:                "openai responses xhigh numeric",
			surface:             "openai",
			path:                "/v1/responses",
			body:                `{"model":"gemini-4-neon","reasoning":{"effort":"xhigh"},"input":"hi"}`,
			wantModel:           "gemini-4-neon-xhigh",
			wantThinkingLevel:   `100`,
			wantMaxOutputTokens: 16_000,
		},
		{
			name:                "responses preserves a smaller client limit",
			surface:             "openai",
			path:                "/v1/responses",
			body:                `{"model":"gemini-4-neon","reasoning":{"effort":"xhigh"},"max_output_tokens":512,"input":"hi"}`,
			wantModel:           "gemini-4-neon-xhigh",
			wantThinkingLevel:   `100`,
			wantMaxOutputTokens: 512,
		},
		{
			name:                "chat caps a larger client limit",
			surface:             "openai",
			path:                "/v1/chat/completions",
			body:                `{"model":"gemini-4-neon","reasoning_effort":"xhigh","max_completion_tokens":32000,"messages":[{"role":"user","content":"hi"}]}`,
			wantModel:           "gemini-4-neon-xhigh",
			wantThinkingLevel:   `100`,
			wantMaxOutputTokens: 16_000,
		},
		{
			name:                "cursor responses medium",
			surface:             "cursor",
			path:                "/v1/responses",
			body:                `{"model":"gemini-4-neon","reasoning":{"effort":"medium"},"input":"hi"}`,
			wantModel:           "gemini-4-neon-medium",
			wantThinkingLevel:   `"MEDIUM"`,
			wantMaxOutputTokens: 64_000,
		},
		{
			name:                "legacy direct wire id",
			surface:             "openai",
			path:                "/v1/chat/completions",
			body:                `{"model":"gemini-4-neon-high","messages":[{"role":"user","content":"hi"}]}`,
			wantModel:           "gemini-4-neon-high",
			wantMaxOutputTokens: 64_000,
		},
	}

	for _, test := range tests {
		t.Run(
			test.name,
			func(t *testing.T) {
				mu.Lock()
				before := len(captured)
				mu.Unlock()

				req := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(test.body))
				req.Header.Set("Content-Type", "application/json")
				req = req.WithContext(
					context.WithValue(req.Context(), ingressLabelKey{}, test.surface),
				)
				rec := httptest.NewRecorder()
				srv.mux.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
				}

				mu.Lock()
				if len(captured) != before+1 {
					mu.Unlock()
					t.Fatalf("captured count = %d, want %d", len(captured), before+1)
				}

				got := captured[before]
				mu.Unlock()

				if got.Model != test.wantModel {
					t.Fatalf("upstream model = %q, want %q", got.Model, test.wantModel)
				}

				if limit := got.Request.GenerationConfig.MaxOutputTokens; limit != test.wantMaxOutputTokens {
					t.Fatalf("maxOutputTokens = %d, want %d", limit, test.wantMaxOutputTokens)
				}

				gotThinking := strings.TrimSpace(
					string(got.Request.GenerationConfig.ThinkingConfig.ThinkingLevel),
				)
				if test.name != "legacy direct wire id" && gotThinking != test.wantThinkingLevel {
					t.Fatalf("thinkingLevel = %s, want %s", gotThinking, test.wantThinkingLevel)
				}
			},
		)
	}
}

func TestHandleModelsCodexCatalogOnBothListeners(t *testing.T) {
	cfg := baseConfig()
	supportsTools := true
	supportsVision := true
	cfg.Codex.Enabled = true
	cfg.ModelProfiles["catalog-test"] = config.AdapterModelProfile{
		Contexts: []config.AdapterModelProfileContext{
			{Name: "default", Tokens: 200_000},
		},
		MaxOutputTokens:  32_000,
		ReasoningEfforts: []config.AdapterReasoningEffort{"low", "high"},
		DefaultEffort:    "high",
		SupportsTools:    &supportsTools,
		SupportsVision:   &supportsVision,
	}
	cfg.Models["catalog-codex"] = config.AdapterModelDeclaration{
		Provider:  config.AdapterModelProviderCodex,
		WireModel: "gpt-catalog-wire",
		Profile:   "catalog-test",
		Advertise: true,
	}

	srv, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	if err != nil {
		t.Fatal(err)
	}

	for _, surface := range []string{"openai", "cursor"} {
		t.Run(
			surface,
			func(t *testing.T) {
				plainReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
				plainReq = plainReq.WithContext(
					context.WithValue(plainReq.Context(), ingressLabelKey{}, surface),
				)
				plainRec := httptest.NewRecorder()
				srv.mux.ServeHTTP(plainRec, plainReq)
				if plainRec.Code != http.StatusOK {
					t.Fatalf("plain status = %d, body = %s", plainRec.Code, plainRec.Body.String())
				}

				var openAIResp ModelsResponse
				if err := json.Unmarshal(plainRec.Body.Bytes(), &openAIResp); err != nil {
					t.Fatalf("decode plain OpenAI models: %v", err)
				}

				if openAIResp.Object != "list" || len(openAIResp.Data) == 0 {
					t.Fatalf("plain response = %+v, want OpenAI list", openAIResp)
				}

				catalogReq := httptest.NewRequest(
					http.MethodGet,
					"/v1/models?client_version=0.179.0",
					nil,
				)
				catalogReq = catalogReq.WithContext(
					context.WithValue(catalogReq.Context(), ingressLabelKey{}, surface),
				)
				catalogRec := httptest.NewRecorder()
				srv.mux.ServeHTTP(catalogRec, catalogReq)
				if catalogRec.Code != http.StatusOK {
					t.Fatalf(
						"catalog status = %d, body = %s",
						catalogRec.Code,
						catalogRec.Body.String(),
					)
				}

				var catalogResp adaptercodex.ModelsCatalogResponse
				if err := json.Unmarshal(catalogRec.Body.Bytes(), &catalogResp); err != nil {
					t.Fatalf("decode Codex catalog: %v", err)
				}

				if len(catalogResp.Models) == 0 {
					t.Fatal("catalog models slice is empty")
				}

				found := false

				for _, model := range catalogResp.Models {
					if model.Slug != "catalog-codex" {
						continue
					}

					found = true
					if model.Visibility != "list" ||
						model.DefaultReasoningLevel != "high" ||
						model.ContextWindow != 200_000 ||
						model.MaxContextWindow != 200_000 ||
						model.MaxTokens != 32_000 ||
						len(model.SupportedReasoningLevels) != 2 {
						t.Fatalf("catalog model = %+v", model)
					}
				}

				if !found {
					t.Fatalf("catalog-codex missing from %+v", catalogResp.Models)
				}
			},
		)
	}
}

func TestHandleModelsFiltersAdvertisedEffortsToEffortWireModels(t *testing.T) {
	cfg := baseConfig()
	supportsTools := true
	supportsVision := true
	cfg.Antigravity = config.AdapterAntigravity{
		Enabled:       true,
		BaseURL:       "http://localhost:8080",
		ClientVersion: "1.2.3",
		ClientID:      "fixture-client",
		ClientSecret:  "fixture-secret",
		Project:       "fixture-project",
	}
	cfg.ModelProfiles["gemini-text-262144"] = config.AdapterModelProfile{
		Contexts: []config.AdapterModelProfileContext{
			{Name: "default", Tokens: 262_144},
		},
		MaxOutputTokens:  65_536,
		ReasoningEfforts: []config.AdapterReasoningEffort{"low", "medium", "high", "xhigh"},
		DefaultEffort:    "medium",
		SupportsTools:    &supportsTools,
		SupportsVision:   &supportsVision,
	}
	cfg.Models["Carbon"] = config.AdapterModelDeclaration{
		Provider:      config.AdapterModelProviderAntigravity,
		Profile:       "gemini-text-262144",
		DefaultEffort: "medium",
		Advertise:     true,
		EffortWireModels: map[config.AdapterReasoningEffort]string{
			"low":    "carbon-low",
			"medium": "carbon-medium",
			"high":   "carbon-high",
		},
	}
	cfg.Models["Helium Tiered"] = config.AdapterModelDeclaration{
		Provider:      config.AdapterModelProviderAntigravity,
		Profile:       "gemini-text-262144",
		DefaultEffort: "high",
		Advertise:     true,
		EffortWireModels: map[config.AdapterReasoningEffort]string{
			"high":  "helium-tiered-high",
			"xhigh": "helium-tiered-xhigh",
		},
	}
	cfg.Models["Gemini Regular"] = config.AdapterModelDeclaration{
		Provider:  config.AdapterModelProviderAntigravity,
		WireModel: "gemini-regular",
		Profile:   "gemini-text-262144",
		Advertise: true,
	}

	srv, err := New(
		t.Context(),
		cfg,
		config.LoggingConfig{},
		Deps{
			ReplyStore: testReplyStore(t),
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

	wantByID := map[string][]string{
		"Carbon":         {"low", "medium", "high"},
		"Helium Tiered":  {"high", "xhigh"},
		"Gemini Regular": {"low", "medium", "high", "xhigh"},
	}

	for _, surface := range []string{"openai", "cursor"} {
		t.Run(
			surface,
			func(t *testing.T) {
				plainReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
				plainReq = plainReq.WithContext(
					context.WithValue(plainReq.Context(), ingressLabelKey{}, surface),
				)
				plainRec := httptest.NewRecorder()
				srv.mux.ServeHTTP(plainRec, plainReq)
				if plainRec.Code != http.StatusOK {
					t.Fatalf("plain status = %d, body = %s", plainRec.Code, plainRec.Body.String())
				}

				var openAIResp ModelsResponse
				if err := json.Unmarshal(plainRec.Body.Bytes(), &openAIResp); err != nil {
					t.Fatalf("decode plain OpenAI models: %v", err)
				}

				plainEfforts := make(map[string][]string, len(openAIResp.Data))
				for _, entry := range openAIResp.Data {
					plainEfforts[entry.ID] = entry.Efforts
				}

				for id, want := range wantByID {
					got, ok := plainEfforts[id]
					if !ok {
						t.Fatalf("plain /v1/models missing %q: %+v", id, openAIResp.Data)
					}

					if !slices.Equal(got, want) {
						t.Fatalf("plain %s efforts = %v, want %v", id, got, want)
					}
				}

				catalogReq := httptest.NewRequest(
					http.MethodGet,
					"/v1/models?client_version=0.179.0",
					nil,
				)
				catalogReq = catalogReq.WithContext(
					context.WithValue(catalogReq.Context(), ingressLabelKey{}, surface),
				)
				catalogRec := httptest.NewRecorder()
				srv.mux.ServeHTTP(catalogRec, catalogReq)
				if catalogRec.Code != http.StatusOK {
					t.Fatalf(
						"catalog status = %d, body = %s",
						catalogRec.Code,
						catalogRec.Body.String(),
					)
				}

				var catalogResp adaptercodex.ModelsCatalogResponse
				if err := json.Unmarshal(catalogRec.Body.Bytes(), &catalogResp); err != nil {
					t.Fatalf("decode Codex catalog: %v", err)
				}

				catalogEfforts := make(map[string][]string, len(catalogResp.Models))
				for _, model := range catalogResp.Models {
					levels := make([]string, 0, len(model.SupportedReasoningLevels))
					for _, level := range model.SupportedReasoningLevels {
						levels = append(levels, level.Effort)
					}

					catalogEfforts[model.Slug] = levels
				}

				for id, want := range wantByID {
					got, ok := catalogEfforts[id]
					if !ok {
						t.Fatalf("catalog /v1/models missing %q: %+v", id, catalogResp.Models)
					}

					if !slices.Equal(got, want) {
						t.Fatalf(
							"catalog %s supported_reasoning_levels = %v, want %v",
							id,
							got,
							want,
						)
					}
				}
			},
		)
	}
}
