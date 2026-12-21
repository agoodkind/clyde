package codex

import (
	"encoding/json"
	"slices"
	"testing"

	adaptermodel "goodkind.io/clyde/internal/adapter/model"
	"goodkind.io/clyde/internal/config"
)

func TestBuildModelsCatalogShapesEntriesAndCapabilities(t *testing.T) {
	entries := []adaptermodel.ResolvedAlias{
		{
			Alias:           "gpt-codex",
			Backend:         adaptermodel.BackendCodex,
			WireModel:       "gpt-codex-wire",
			Context:         372_000,
			MaxOutputTokens: 128_000,
			Efforts:         []string{"low", "medium", "high", "xhigh", "max", "custom"},
			DefaultEffort:   "high",
			SupportsTools:   true,
			SupportsVision:  true,
			Advertise:       true,
			TransportLimits: map[config.AdapterModelTransport]int{
				config.AdapterModelTransportCodexHTTP:      272_000,
				config.AdapterModelTransportCodexWebsocket: 372_000,
			},
		},
		{
			Alias:           "gemini-4-neon",
			Backend:         adaptermodel.BackendAntigravity,
			WireModel:       "gemini-4-neon-high",
			Context:         1_000_000,
			MaxOutputTokens: 64_000,
			Efforts:         []string{"low", "high"},
			SupportsTools:   true,
			SupportsVision:  false,
			Advertise:       true,
		},
	}

	httpCatalog := BuildModelsCatalog(entries, CapabilityMode{WebsocketEnabled: false})
	raw, err := json.Marshal(httpCatalog)
	if err != nil {
		t.Fatalf("marshal catalog: %v", err)
	}

	var decoded ModelsCatalogResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal catalog: %v", err)
	}

	if len(decoded.Models) != 2 {
		t.Fatalf("models count = %d, want 2", len(decoded.Models))
	}

	codexModel := decoded.Models[0]
	if codexModel.Slug != "gpt-codex" ||
		codexModel.DisplayName != "gpt-codex" ||
		codexModel.Visibility != "list" ||
		codexModel.DefaultReasoningLevel != "high" ||
		codexModel.ContextWindow != 272_000 ||
		codexModel.MaxContextWindow != 372_000 ||
		codexModel.MaxTokens != 128_000 ||
		!codexModel.SupportsParallelTools ||
		!codexModel.SupportsReasoningSummary ||
		!codexModel.SupportedInAPI ||
		codexModel.ShellType != "shell_command" ||
		codexModel.PreferWebsockets ||
		codexModel.TruncationPolicy.Mode != "tokens" ||
		codexModel.TruncationPolicy.Limit != 10_000 ||
		codexModel.MinimalClientVersion != "0.0.0" {
		t.Fatalf("codex model = %+v", codexModel)
	}

	if !slices.Equal(codexModel.InputModalities, []string{"text", "image"}) {
		t.Fatalf("codex input_modalities = %v, want [text image]", codexModel.InputModalities)
	}

	if len(codexModel.SupportedReasoningLevels) != 6 {
		t.Fatalf("levels = %+v, want 6", codexModel.SupportedReasoningLevels)
	}

	for _, level := range codexModel.SupportedReasoningLevels {
		if level.Description == "" {
			t.Fatalf("effort %q missing description", level.Effort)
		}
	}

	if codexModel.SupportedReasoningLevels[5].Description != "Reasoning effort level custom" {
		t.Fatalf("custom description = %q", codexModel.SupportedReasoningLevels[5].Description)
	}

	geminiModel := decoded.Models[1]
	if geminiModel.DefaultReasoningLevel != "low" ||
		!slices.Equal(geminiModel.InputModalities, []string{"text"}) ||
		geminiModel.PreferWebsockets ||
		geminiModel.ContextWindow != 1_000_000 ||
		geminiModel.MaxContextWindow != 1_000_000 {
		t.Fatalf("gemini model = %+v", geminiModel)
	}

	wsCatalog := BuildModelsCatalog(entries, CapabilityMode{WebsocketEnabled: true})
	if !wsCatalog.Models[0].PreferWebsockets || wsCatalog.Models[0].ContextWindow != 372_000 {
		t.Fatalf(
			"ws codex model = %+v, want prefer_websockets true and 372000",
			wsCatalog.Models[0],
		)
	}

	if wsCatalog.Models[1].PreferWebsockets {
		t.Fatalf("ws non-codex model = %+v, want prefer_websockets false", wsCatalog.Models[1])
	}
}
