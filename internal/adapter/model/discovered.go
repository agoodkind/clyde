package model

import (
	"maps"
	"slices"

	"goodkind.io/clyde/internal/adapter/modeldiscovery"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/slogger"
)

const (
	discoveredLongContextTokens = 1_000_000
	discoveredLongContextSuffix = "[1m]"
)

// WithDiscovered returns a copy of the registry with exact records for each
// upstream model.
//
// A name that the config already declares keeps its config record and becomes
// listed. The source registry does not change.
//
// Names added for each model M:
//   - M, with the default effort medium when M supports it.
//   - M[1m], when M accepts at least one million input tokens.
//   - M-<effort>, bound to that effort, for each effort M supports.
func (registry *Registry) WithDiscovered(models []modeldiscovery.Model) *Registry {
	if registry == nil {
		return nil
	}

	merged := *registry
	merged.exact = maps.Clone(registry.exact)
	merged.advertised = maps.Clone(registry.advertised)

	for _, discovered := range models {
		merged.addDiscoveredModel(discovered)
	}

	modelCatalogLog.Logger().Debug(
		"adapter.registry.discovered_merged",
		"concern",
		slogger.ConcernAdapterModelsCatalog,
		"models",
		len(models),
		"aliases",
		len(merged.exact),
		"advertised",
		len(merged.advertised),
	)

	return &merged
}

func (registry *Registry) addDiscoveredModel(discovered modeldiscovery.Model) {
	registry.addDiscoveredName(
		discovered.ID,
		registry.discoveredResolved(discovered, discovered.ID, ""),
	)

	if discovered.MaxInputTokens >= discoveredLongContextTokens {
		longContextID := discovered.ID + discoveredLongContextSuffix
		registry.addDiscoveredName(
			longContextID,
			registry.discoveredResolved(discovered, longContextID, ""),
		)
	}

	for _, effort := range discovered.Efforts {
		registry.addDiscoveredName(
			discovered.ID+"-"+effort,
			registry.discoveredResolved(discovered, discovered.ID, effort),
		)
	}
}

func (registry *Registry) addDiscoveredName(name string, resolved ResolvedAlias) {
	key := modelKey(name)
	if existing, exists := registry.exact[key]; exists {
		if existing.providerEnabled {
			existing.resolved.Advertise = true
			registry.exact[key] = existing
			registry.advertised[key] = existing.resolved
		}

		return
	}

	err := registry.addExact(
		name,
		resolved,
		registry.anthropicEnabled,
		config.AdapterReasoningEffort(resolved.Effort),
		true,
	)
	if err != nil {
		modelCatalogLog.Logger().Warn(
			"adapter.registry.discovered_name_skipped",
			"concern",
			slogger.ConcernAdapterModelsCatalog,
			"alias",
			name,
			"err",
			err,
		)
	}
}

func (registry *Registry) discoveredResolved(
	discovered modeldiscovery.Model,
	wireModel string,
	boundEffort string,
) ResolvedAlias {
	defaultEffort := ""
	if slices.Contains(discovered.Efforts, EffortMedium) {
		defaultEffort = EffortMedium
	}

	thinking := ""
	var thinkingModes []string

	if discovered.AdaptiveThinking {
		thinking = ThinkingAdaptive
		thinkingModes = []string{ThinkingAdaptive}
	}

	tools := true
	vision := discovered.SupportsVision

	return ResolvedAlias{
		Alias:                  "",
		Backend:                BackendAnthropic,
		WireModel:              wireModel,
		Profile:                "",
		Instructions:           "",
		SyntheticThinkingStyle: "",
		Context:                discovered.MaxInputTokens,
		TransportLimits:        map[config.AdapterModelTransport]int{},
		Efforts:                slices.Clone(discovered.Efforts),
		EffortWireValues:       map[string]string{},
		EffortWireModels:       map[string]string{},
		EffortMaxOutputTokens:  nil,
		DefaultEffort:          defaultEffort,
		Effort:                 boundEffort,
		WireEffort:             "",
		ThinkingModes:          thinkingModes,
		Thinking:               thinking,
		ThinkingBudgetTokens:   0,
		MaxOutputTokens:        discovered.MaxOutputTokens,
		ToolsCapability:        &tools,
		VisionCapability:       &vision,
		SupportsTools:          tools,
		SupportsVision:         vision,
		PassthroughOverride:    "",
		PassthroughConfig: config.AdapterPassthroughOverride{
			BaseURL:    "",
			APIKey:     "",
			APIKeyEnv:  "",
			APIKeyFile: nil,
			Model:      "",
		},
		OpenAICompatPassthrough: config.AdapterOpenAICompatPassthrough{
			BaseURL:    "",
			APIKey:     "",
			APIKeyEnv:  "",
			APIKeyFile: nil,
			Model:      "",
		},
		Pricing: config.AdapterModelPricing{
			InputPerMTok:      0,
			OutputPerMTok:     0,
			CacheWritePerMTok: 0,
			CacheReadPerMTok:  0,
		},
		WireProfile: registry.anthropicWireProfile,
		Advertise:   false,
	}
}
