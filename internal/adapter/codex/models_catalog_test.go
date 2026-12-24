package codex

import (
	"encoding/json"
	"slices"
	"strings"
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

	rawText := string(raw)

	for _, wantSnippet := range []string{
		`"priority":0`,
		`"priority":1`,
		`"support_verbosity":false`,
		`"experimental_supported_tools":[]`,
		`"model_messages":{"instructions_template":""}`,
		`"supports_search_tool":true`,
		`"apply_patch_tool_type":"freeform"`,
		`"include_apps_usage_instructions":false`,
	} {
		if !strings.Contains(rawText, wantSnippet) {
			t.Fatalf("catalog json missing %s: %s", wantSnippet, rawText)
		}
	}

	codexModel := decoded.Models[0]
	if codexModel.Slug != "gpt-codex" ||
		codexModel.DisplayName != "gpt-codex" ||
		codexModel.Visibility != "list" ||
		codexModel.DefaultReasoningLevel != "high" ||
		codexModel.ContextWindow != 272_000 ||
		codexModel.MaxContextWindow != 372_000 ||
		codexModel.MaxTokens != 128_000 ||
		codexModel.Priority != 0 ||
		codexModel.SupportVerbosity ||
		codexModel.ExperimentalSupportedTools == nil ||
		len(codexModel.ExperimentalSupportedTools) != 0 ||
		codexModel.ModelMessages.InstructionsTemplate != "" ||
		!codexModel.SupportsParallelTools ||
		!codexModel.SupportsSearchTool ||
		codexModel.ApplyPatchToolType != "freeform" ||
		codexModel.IncludeAppsUsageInstructions ||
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
		geminiModel.Priority != 1 ||
		geminiModel.SupportVerbosity ||
		geminiModel.ExperimentalSupportedTools == nil ||
		len(geminiModel.ExperimentalSupportedTools) != 0 ||
		geminiModel.ModelMessages.InstructionsTemplate != "" ||
		!slices.Equal(geminiModel.InputModalities, []string{"text"}) ||
		!geminiModel.SupportsSearchTool ||
		geminiModel.ApplyPatchToolType != "freeform" ||
		geminiModel.IncludeAppsUsageInstructions ||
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

func TestBuildModelsCatalogFiltersEffortsToEffortWireModels(t *testing.T) {
	entries := []adaptermodel.ResolvedAlias{
		{
			Alias:           "Carbon",
			Backend:         adaptermodel.BackendAntigravity,
			Context:         262_144,
			MaxOutputTokens: 65_536,
			Efforts:         []string{"low", "medium", "high", "xhigh"},
			DefaultEffort:   "medium",
			EffortWireModels: map[string]string{
				"low":    "carbon-low",
				"medium": "carbon-medium",
				"high":   "carbon-high",
			},
			Advertise: true,
		},
		{
			Alias:           "Helium Tiered",
			Backend:         adaptermodel.BackendAntigravity,
			Context:         262_144,
			MaxOutputTokens: 65_536,
			Efforts:         []string{"low", "medium", "high", "xhigh"},
			DefaultEffort:   "high",
			EffortWireModels: map[string]string{
				"high":  "helium-tiered-high",
				"xhigh": "helium-tiered-xhigh",
			},
			Advertise: true,
		},
		{
			Alias:           "Gemini Regular",
			Backend:         adaptermodel.BackendAntigravity,
			WireModel:       "gemini-regular",
			Context:         262_144,
			MaxOutputTokens: 65_536,
			Efforts:         []string{"low", "medium", "high", "xhigh"},
			DefaultEffort:   "medium",
			Advertise:       true,
		},
	}

	catalog := BuildModelsCatalog(entries, CapabilityMode{WebsocketEnabled: false})
	wantBySlug := map[string][]string{
		"Carbon":         {"low", "medium", "high"},
		"Helium Tiered":  {"high", "xhigh"},
		"Gemini Regular": {"low", "medium", "high", "xhigh"},
	}

	if len(catalog.Models) != len(wantBySlug) {
		t.Fatalf("models count = %d, want %d", len(catalog.Models), len(wantBySlug))
	}

	for _, model := range catalog.Models {
		got := make([]string, 0, len(model.SupportedReasoningLevels))
		for _, level := range model.SupportedReasoningLevels {
			got = append(got, level.Effort)
		}

		want, ok := wantBySlug[model.Slug]
		if !ok {
			t.Fatalf("unexpected model slug %q", model.Slug)
		}

		if !slices.Equal(got, want) {
			t.Fatalf("%s supported_reasoning_levels = %v, want %v", model.Slug, got, want)
		}
	}
}
