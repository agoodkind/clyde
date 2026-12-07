package model

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/modeldiscovery"
	"goodkind.io/clyde/internal/config"
)

func discoveredTestModels() []modeldiscovery.Model {
	return []modeldiscovery.Model{
		{
			ID:               "claude-sonnet-9",
			DisplayName:      "Claude Sonnet 9",
			Line:             "sonnet",
			MaxInputTokens:   1_000_000,
			MaxOutputTokens:  64_000,
			Efforts:          []string{"low", "medium", "high"},
			SupportsVision:   true,
			AdaptiveThinking: true,
		},
		{
			ID:               "claude-haiku-9",
			DisplayName:      "Claude Haiku 9",
			Line:             "haiku",
			MaxInputTokens:   200_000,
			MaxOutputTokens:  32_000,
			Efforts:          nil,
			SupportsVision:   false,
			AdaptiveThinking: false,
		},
	}
}

func listedAliases(registry *Registry) []string {
	aliases := make([]string, 0, len(registry.List()))
	for _, resolved := range registry.List() {
		aliases = append(aliases, resolved.Alias)
	}

	return aliases
}

func TestWithDiscoveredAddsModelLongContextAndEffortNames(t *testing.T) {
	registry, err := NewRegistry(exactCatalogConfig())
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	merged := registry.WithDiscovered(discoveredTestModels())
	want := []string{
		"claude-haiku-9",
		"claude-sonnet-9",
		"claude-sonnet-9-high",
		"claude-sonnet-9-low",
		"claude-sonnet-9-medium",
		"claude-sonnet-9[1m]",
		"gpt-alias",
		"gpt-exact",
	}
	if got := listedAliases(merged); !slices.Equal(got, want) {
		t.Fatalf("listed = %v, want %v", got, want)
	}

	if got := listedAliases(registry); slices.Contains(got, "claude-sonnet-9") {
		t.Fatalf("WithDiscovered mutated the source registry: %v", got)
	}

	base, effort, err := merged.Resolve(IngressOpenAI, "claude-sonnet-9", "")
	if err != nil {
		t.Fatalf("Resolve base: %v", err)
	}

	if effort != "medium" || base.WireModel != "claude-sonnet-9" || base.Context != 1_000_000 ||
		base.MaxOutputTokens != 64_000 || !base.SupportsVision || !base.SupportsTools ||
		base.Thinking != ThinkingAdaptive || base.Backend != BackendAnthropic {
		t.Fatalf("base = %+v effort %q", base, effort)
	}

	longContext, _, err := merged.Resolve(IngressOpenAI, "claude-sonnet-9[1m]", "")
	if err != nil {
		t.Fatalf("Resolve long context: %v", err)
	}

	if longContext.WireModel != "claude-sonnet-9[1m]" {
		t.Fatalf("long context wire model = %q", longContext.WireModel)
	}

	haiku, haikuEffort, err := merged.Resolve(IngressOpenAI, "claude-haiku-9", "")
	if err != nil {
		t.Fatalf("Resolve haiku: %v", err)
	}

	if haikuEffort != "" || haiku.Thinking != "" || haiku.SupportsVision {
		t.Fatalf("haiku = %+v effort %q", haiku, haikuEffort)
	}
}

func TestWithDiscoveredBindsEffortNames(t *testing.T) {
	registry, err := NewRegistry(exactCatalogConfig())
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	merged := registry.WithDiscovered(discoveredTestModels())

	resolved, effort, err := merged.Resolve(IngressOpenAI, "claude-sonnet-9-high", "")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if effort != "high" || resolved.WireModel != "claude-sonnet-9" {
		t.Fatalf("effort/wire = %q/%q, want high/claude-sonnet-9", effort, resolved.WireModel)
	}

	_, _, err = merged.Resolve(IngressOpenAI, "claude-sonnet-9-high", "low")

	var typedErr *ResolveError
	if !errors.As(err, &typedErr) || typedErr.Kind != ResolveErrorInvalidRequest ||
		!strings.Contains(err.Error(), "conflicts") {
		t.Fatalf("error = %v, want effort conflict", err)
	}
}

func TestWithDiscoveredKeepsConfigRecordAndListsIt(t *testing.T) {
	cfg := exactCatalogConfig()
	cfg.Models["claude-sonnet-9"] = config.AdapterModelDeclaration{
		Provider:  config.AdapterModelProviderAnthropic,
		WireModel: "claude-sonnet-9-configured",
		Profile:   "standard",
		Advertise: false,
	}

	registry, err := NewRegistry(cfg)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	merged := registry.WithDiscovered(discoveredTestModels())
	if got := listedAliases(merged); !slices.Contains(got, "claude-sonnet-9") {
		t.Fatalf("listed = %v, want claude-sonnet-9", got)
	}

	resolved, _, err := merged.Resolve(IngressOpenAI, "claude-sonnet-9", "")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if resolved.WireModel != "claude-sonnet-9-configured" || resolved.Context != 100 {
		t.Fatalf("resolved = %+v, want config record", resolved)
	}
}
