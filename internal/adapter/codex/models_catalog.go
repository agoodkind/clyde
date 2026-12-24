package codex

import (
	adaptermodel "goodkind.io/clyde/internal/adapter/model"
	"goodkind.io/clyde/internal/config"
)

const (
	catalogShellCommand          = "shell_command"
	catalogApplyPatchFreeform    = "freeform"
	catalogVisibilityList        = "list"
	catalogTruncationModeTokens  = "tokens"
	catalogDefaultTruncationCap  = 10_000
	catalogMinimalClientVersion  = "0.0.0"
	catalogInputModalityText     = "text"
	catalogInputModalityImage    = "image"
	effortDescriptionLow         = "Fast responses with lighter reasoning"
	effortDescriptionMedium      = "Balanced speed and reasoning depth"
	effortDescriptionHigh        = "Greater reasoning depth for complex problems"
	effortDescriptionXHigh       = "Extra high reasoning depth for difficult problems"
	effortDescriptionMax         = "Maximum reasoning depth"
	effortDescriptionFallbackPre = "Reasoning effort level "
)

// ModelsCatalogResponse is the Codex CLI model catalog payload returned for
// GET /v1/models requests that supply a client_version query parameter.
type ModelsCatalogResponse struct {
	Models []CatalogModel `json:"models"`
}

// CatalogModelMessages configures instruction templates expected by Codex CLI.
type CatalogModelMessages struct {
	InstructionsTemplate string `json:"instructions_template"`
}

// CatalogModel describes one advertised model in the Codex CLI catalog.
type CatalogModel struct {
	Slug                         string                  `json:"slug"`
	DisplayName                  string                  `json:"display_name"`
	Description                  string                  `json:"description"`
	DefaultReasoningLevel        string                  `json:"default_reasoning_level,omitempty"`
	SupportedReasoningLevels     []CatalogReasoningLevel `json:"supported_reasoning_levels"`
	ContextWindow                int                     `json:"context_window"`
	MaxContextWindow             int                     `json:"max_context_window"`
	MaxTokens                    int                     `json:"max_tokens"`
	Priority                     int                     `json:"priority"`
	SupportVerbosity             bool                    `json:"support_verbosity"`
	ExperimentalSupportedTools   []string                `json:"experimental_supported_tools"`
	ModelMessages                CatalogModelMessages    `json:"model_messages"`
	SupportsReasoningSummary     bool                    `json:"supports_reasoning_summaries"`
	SupportsParallelTools        bool                    `json:"supports_parallel_tool_calls"`
	SupportsSearchTool           bool                    `json:"supports_search_tool"`
	ApplyPatchToolType           string                  `json:"apply_patch_tool_type,omitempty"`
	IncludeAppsUsageInstructions bool                    `json:"include_apps_usage_instructions"`
	SupportedInAPI               bool                    `json:"supported_in_api"`
	ShellType                    string                  `json:"shell_type"`
	Visibility                   string                  `json:"visibility"`
	InputModalities              []string                `json:"input_modalities"`
	TruncationPolicy             CatalogTruncationPolicy `json:"truncation_policy"`
	PreferWebsockets             bool                    `json:"prefer_websockets"`
	MinimalClientVersion         string                  `json:"minimal_client_version"`
}

// CatalogReasoningLevel describes one selectable reasoning effort tier.
type CatalogReasoningLevel struct {
	Effort      string `json:"effort"`
	Description string `json:"description"`
}

// CatalogTruncationPolicy defines the token truncation limit for Codex CLI.
type CatalogTruncationPolicy struct {
	Mode  string `json:"mode"`
	Limit int    `json:"limit"`
}

// BuildModelsCatalog converts advertised registry entries into the Codex CLI
// catalog response shape.
//
// Each entry maps its alias, context limits, reasoning tiers, and modalities
// into a CatalogModel. Backend-specific transport limits adjust ContextWindow
// while MaxContextWindow retains the advertised ceiling. Websocket preference
// is enabled only for Codex backend entries when mode.WebsocketEnabled is true.
//
// For example, the catalog includes these fields for Carbon with a
// 262,144-token context window and medium reasoning effort by default.
//
//	{"slug":"Carbon","context_window":262144,"default_reasoning_level":"medium"}
func BuildModelsCatalog(
	entries []adaptermodel.ResolvedAlias,
	mode CapabilityMode,
) ModelsCatalogResponse {
	models := make([]CatalogModel, 0, len(entries))
	for idx, entry := range entries {
		models = append(models, catalogModelFromAlias(entry, mode, idx))
	}

	return ModelsCatalogResponse{Models: models}
}

func catalogModelFromAlias(
	entry adaptermodel.ResolvedAlias,
	mode CapabilityMode,
	priority int,
) CatalogModel {
	contextWindow := entry.Context
	maxContextWindow := entry.Context
	switch entry.Backend {
	case adaptermodel.BackendCodex:
		report := CapabilityReportForModel(entry, mode)
		contextWindow = report.ObservedContextWindow
		if report.AdvertisedContextWindow > maxContextWindow {
			maxContextWindow = report.AdvertisedContextWindow
		}
	case adaptermodel.BackendAnthropic:
		if limit := entry.TransportLimits[config.AdapterModelTransportAnthropic]; limit > 0 {
			contextWindow = limit
		}
	case adaptermodel.BackendClaude,
		adaptermodel.BackendAntigravity,
		adaptermodel.BackendPassthroughOverride:
	}

	supportedEfforts := catalogSupportedEfforts(entry)

	levels := make([]CatalogReasoningLevel, 0, len(supportedEfforts))
	for _, effort := range supportedEfforts {
		levels = append(
			levels,
			CatalogReasoningLevel{
				Effort:      effort,
				Description: defaultEffortDescription(effort),
			},
		)
	}

	defaultReasoning := entry.DefaultEffort
	if defaultReasoning == "" {
		defaultReasoning = entry.Effort
	}

	if defaultReasoning == "" && len(supportedEfforts) > 0 {
		defaultReasoning = supportedEfforts[0]
	}

	inputModalities := []string{catalogInputModalityText}
	if entry.SupportsVision {
		inputModalities = append(inputModalities, catalogInputModalityImage)
	}

	truncationLimit := catalogDefaultTruncationCap
	if contextWindow > 0 && contextWindow < truncationLimit {
		truncationLimit = contextWindow
	}

	preferWebsockets := mode.WebsocketEnabled && entry.Backend == adaptermodel.BackendCodex

	applyPatchToolType := ""
	if entry.SupportsTools {
		applyPatchToolType = catalogApplyPatchFreeform
	}

	return CatalogModel{
		Slug:                         entry.Alias,
		DisplayName:                  entry.Alias,
		Description:                  entry.Alias + " (" + entry.Backend.String() + ")",
		DefaultReasoningLevel:        defaultReasoning,
		SupportedReasoningLevels:     levels,
		ContextWindow:                contextWindow,
		MaxContextWindow:             maxContextWindow,
		MaxTokens:                    entry.MaxOutputTokens,
		Priority:                     priority,
		SupportVerbosity:             false,
		ExperimentalSupportedTools:   []string{},
		ModelMessages:                CatalogModelMessages{InstructionsTemplate: ""},
		SupportsReasoningSummary:     len(levels) > 0,
		SupportsParallelTools:        entry.SupportsTools,
		SupportsSearchTool:           entry.SupportsTools,
		ApplyPatchToolType:           applyPatchToolType,
		IncludeAppsUsageInstructions: false,
		SupportedInAPI:               true,
		ShellType:                    catalogShellCommand,
		Visibility:                   catalogVisibilityList,
		InputModalities:              inputModalities,
		TruncationPolicy: CatalogTruncationPolicy{
			Mode:  catalogTruncationModeTokens,
			Limit: truncationLimit,
		},
		PreferWebsockets:     preferWebsockets,
		MinimalClientVersion: catalogMinimalClientVersion,
	}
}

func catalogSupportedEfforts(entry adaptermodel.ResolvedAlias) []string {
	return adaptermodel.FilterEffortsForWireModels(entry.Efforts, entry.EffortWireModels)
}

func defaultEffortDescription(effort string) string {
	switch effort {
	case adaptermodel.EffortLow:
		return effortDescriptionLow
	case adaptermodel.EffortMedium:
		return effortDescriptionMedium
	case adaptermodel.EffortHigh:
		return effortDescriptionHigh
	case adaptermodel.EffortXHigh:
		return effortDescriptionXHigh
	case adaptermodel.EffortMax:
		return effortDescriptionMax
	default:
		return effortDescriptionFallbackPre + effort
	}
}
