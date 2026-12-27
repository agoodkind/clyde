package anthropicbackend

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"goodkind.io/clyde/internal/adapter/anthropic"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterrender "goodkind.io/clyde/internal/adapter/render"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
)

// requestAlias returns the caller-facing model alias for a resolved
// request. It prefers the normalized Cursor model and falls back to the
// raw OpenAI model so logs and response `model` fields carry the alias
// the client sent, matching the prior ResolvedAlias-based behavior.
func requestAlias(resolved *adapterresolver.ResolvedRequest) string {
	if resolved == nil {
		return ""
	}

	if alias := strings.TrimSpace(resolved.Cursor.NormalizedModel); alias != "" {
		return alias
	}

	return strings.TrimSpace(resolved.OpenAI.Model)
}

// FineGrainedToolStreamingBeta is part of Clyde's typed adapter surface.
const FineGrainedToolStreamingBeta = "fine-grained-tool-streaming-2025-05-14"

// BuildRequestConfig is part of Clyde's typed adapter surface.
type BuildRequestConfig struct {
	SystemPromptPrefix              string
	UserAgent                       string
	CCVersion                       string
	CCEntrypoint                    string
	JSONSystemPrompt                string
	PromptCachingEnabled            *bool
	PromptCacheTTL                  string
	SubagentPromptCacheTTL          string
	IsSubagent                      bool
	PromptCacheScope                string
	ToolResultCacheReferenceEnabled bool
	// Identity sources metadata.user_id. AccountUUID and DeviceID
	// stay constant across requests; the per-request session_id is
	// taken from Cursor's metadata.cursorConversationId via
	// BuildRequest's req.User parameter.
	Identity anthropic.Identity
	// InboundThinkingMaterialization controls how the assistant block
	// builder shapes round-tripped synthetic thinking envelopes that
	// Cursor replays back to us. Empty string falls through to
	// [adapterrender.MaterializeNativeThinkingBlock] (the Anthropic
	// default) so existing call sites stay correct without ceremony.
	InboundThinkingMaterialization adapterrender.MaterializationStrategy
	// PreviousMessageID is the most recent upstream Anthropic message ID for
	// this conversation, if any.
	PreviousMessageID string
	// PreviousMessageIDs lists prior upstream Anthropic message IDs for
	// data_flow.previous_message_ids.
	PreviousMessageIDs []string
	// ThreadType sets thread.type (for example "create" or "continue"). An empty
	// value defaults to ThreadTypeForLineage when EmitLineageFields is set.
	ThreadType string
	// EmitLineageFields opts into emitting data_flow, diagnostics (when
	// adaptive thinking is active), and thread even before a prior message ID
	// exists.
	EmitLineageFields bool
	Logger            *slog.Logger
}

// BuildRequest is part of Clyde's typed adapter surface.
func BuildRequest(
	ctx context.Context,
	req adapteropenai.ChatRequest,
	resolved *adapterresolver.ResolvedRequest,
	effort string,
	cfg BuildRequestConfig,
	reqID string,
) (anthropic.Request, error) {
	maxTok := ResolveMaxTokens(requestedOutputTokens(req), resolved)
	strategy := cfg.InboundThinkingMaterialization
	if strategy == "" {
		strategy = adapterrender.MaterializeNativeThinkingBlock
	}

	visionDisabled := resolved != nil && resolved.VisionCapability != nil &&
		!*resolved.VisionCapability
	tr, err := TranslateRequestWithVision(
		req,
		cfg.SystemPromptPrefix,
		maxTok,
		strategy,
		visionDisabled,
	)
	if err != nil {
		return anthropic.Request{}, err
	}

	sysBlocks := buildRequestSystemBlocks(tr.System, resolved, cfg)
	tr.System = ""

	strippedModel := StripContextSuffix(resolved.Model)
	out, cacheStats := ToAPIRequest(tr, strippedModel, cfg.ToolResultCacheReferenceEnabled)
	logToolResultCacheReference(ctx, cfg, resolved, reqID, strippedModel, cacheStats)

	out.SystemBlocks = sysBlocks

	applySamplingAndStop(&out, req)
	out.RequestHeaders = requestMetadataHeaders(req, reqID, cfg.IsSubagent)

	// Note: claude-cli does NOT send fine-grained-tool-streaming-2025-05-14
	// (verified against the local Claude Code MITM baseline). The flavor's
	// beta header is the canonical set; do not append it here.
	if effort != "" && effort != adapterresolver.EffortNone.String() {
		out.OutputConfig = &anthropic.OutputConfig{Effort: effort, Format: nil}
	}

	ApplyThinkingConfig(&out, resolved, strippedModel)
	if userID := cfg.Identity.EncodeUserID(); userID != "" {
		out.Metadata = &anthropic.RequestMetadata{UserID: userID}
	}

	// claude-cli sends context_management.clear_thinking when thinking
	// is on (adaptive or enabled). The Stream flag on out is always
	// false at this stage; response_runtime sets it on streaming
	// dispatch. We mirror claude-cli's gate (thinking-on only) so the
	// upstream cache fingerprint matches whether streamed or not.
	if out.Thinking != nil && out.Thinking.Type != thinkingTypeDisabled {
		out.ContextManagement = &anthropic.ContextManagement{
			Edits: []anthropic.ContextManagementEdit{
				{
					Type: "clear_thinking_20251015",
					Keep: "all",
				},
			},
		}
	}

	applyConversationLineage(&out, cfg)
	out.FeatureVector = resolvedRequestFeatureVector(out, resolved.WireProfile, cfg)

	return out, nil
}

func buildRequestSystemBlocks(
	rawSystem string,
	resolved *adapterresolver.ResolvedRequest,
	cfg BuildRequestConfig,
) []anthropic.SystemBlock {
	callerSystem := stripSystemPrefix(rawSystem, cfg.SystemPromptPrefix)
	if instr := strings.TrimSpace(resolved.Instructions); instr != "" {
		if callerSystem == "" {
			callerSystem = instr
		} else {
			callerSystem = instr + "\n\n" + callerSystem
		}
	}

	if instr := strings.TrimSpace(cfg.JSONSystemPrompt); instr != "" {
		if callerSystem == "" {
			callerSystem = instr
		} else {
			callerSystem = callerSystem + "\n\n" + instr
		}
	}

	cliVersion := anthropic.VersionFromUserAgent(cfg.UserAgent)
	if cliVersion == "" {
		cliVersion = cfg.CCVersion
	}

	billingHeader := anthropic.BuildAttributionHeader(cliVersion, cfg.CCEntrypoint)
	billingHeader = MutateBillingForProbe(billingHeader, cliVersion, cfg.CCEntrypoint)

	cachingEnabled := true
	if cfg.PromptCachingEnabled != nil {
		cachingEnabled = *cfg.PromptCachingEnabled
	}

	ttl := normalizePromptCacheTTL(cfg.PromptCacheTTL)
	if cfg.IsSubagent {
		if subTTL := normalizePromptCacheTTL(cfg.SubagentPromptCacheTTL); subTTL != "" {
			ttl = subTTL
		}
	}

	return BuildSystemBlocks(
		billingHeader,
		cfg.SystemPromptPrefix,
		callerSystem,
		ttl,
		normalizePromptCacheScope(cfg.PromptCacheScope),
		cachingEnabled,
	)
}

func requestMetadataHeaders(
	req adapteropenai.ChatRequest,
	reqID string,
	isSubagent bool,
) *anthropic.RequestMetadataHeaders {
	requestClass := "main"
	firstPartyRequestClass := requestClass
	if isSubagent {
		requestClass = "subagent"
		firstPartyRequestClass = "blocking-subagent"
	}

	metadata := req.MetadataValues()

	return &anthropic.RequestMetadataHeaders{
		ClientRequestID:        reqID,
		PromptID:               reqID,
		RequestClass:           requestClass,
		FirstPartyRequestClass: firstPartyRequestClass,
		DispatchID:             "",
		RoutingHint:            "",
		UsageLimit:             "",
		AgentID:                metadata.FirstString("agent_id", "agentId"),
		AgentType:              metadata.FirstString("agent_type", "agentType", "agent_role"),
		ParentAgentID:          metadata.FirstString("parent_agent_id", "parentAgentId"),
		PrevToolDurations:      "",
		Compaction:             "",
		ContextCompacted:       "",
	}
}

func applyConversationLineage(out *anthropic.Request, cfg BuildRequestConfig) {
	threadType := strings.TrimSpace(cfg.ThreadType)
	previousMessageID := strings.TrimSpace(cfg.PreviousMessageID)
	if !cfg.EmitLineageFields && threadType == "" && previousMessageID == "" {
		return
	}

	if threadType == "" && cfg.EmitLineageFields {
		threadType = anthropic.ThreadTypeForLineage(previousMessageID)
	}

	if threadType != "" {
		threadPrev := previousMessageID
		if threadType == anthropic.ThreadTypeCreate {
			threadPrev = ""
		}

		out.Thread = &anthropic.Thread{
			Type:              threadType,
			PreviousMessageID: threadPrev,
		}
	}

	if out.Thinking != nil && out.Thinking.Type == "adaptive" {
		var prev *string
		if previousMessageID != "" {
			prevCopy := previousMessageID
			prev = &prevCopy
		}

		out.Diagnostics = &anthropic.Diagnostics{
			PreviousMessageID: prev,
		}
	}

	complete := true
	out.DataFlow = &anthropic.DataFlow{
		Session:            nil,
		Complete:           &complete,
		PreviousMessageIDs: copyOrEmptyStringSlice(cfg.PreviousMessageIDs),
		Edges:              json.RawMessage("[]"),
		DerivedFrom:        json.RawMessage("[]"),
		Connectors:         nil,
	}
}

func copyOrEmptyStringSlice(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}

	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}

	return out
}

func logToolResultCacheReference(
	ctx context.Context,
	cfg BuildRequestConfig,
	resolved *adapterresolver.ResolvedRequest,
	reqID string,
	strippedModel string,
	cacheStats CacheBreakpointStats,
) {
	if cacheStats.ToolResultCandidates <= 0 || cfg.Logger == nil {
		return
	}

	level := slog.LevelInfo
	if cfg.ToolResultCacheReferenceEnabled {
		level = slog.LevelWarn
	}

	cfg.Logger.LogAttrs(
		ctx,
		level,
		"adapter.cache_breakpoints.tool_result_cache_reference",
		slog.String("concern", "adapter.chat.render"),
		slog.String("component", "adapter"),
		slog.String("subcomponent", "oauth"),
		slog.String("request_id", reqID),
		slog.String("alias", requestAlias(resolved)),
		slog.String("model", strippedModel),
		slog.Bool("enabled", cfg.ToolResultCacheReferenceEnabled),
		slog.Int("tool_result_candidates", cacheStats.ToolResultCandidates),
		slog.Int("tool_result_applied", cacheStats.ToolResultApplied),
	)
}

// anthropicTemperatureMax is the upper bound Anthropic accepts for the
// temperature sampling knob. OpenAI clients may send up to 2.0, so the
// builder clamps to this value rather than forwarding a request the
// Anthropic API would reject with a 400.
const anthropicTemperatureMax = 1.0

// anthropicTemperatureMin is the lower bound Anthropic accepts for
// temperature. Clamping the low end guards against a malformed
// out-of-range client value.
const anthropicTemperatureMin = 0.0

// applySamplingAndStop forwards the caller's temperature, top_p, and
// stop knobs onto the Anthropic request. It is additive and present
// only: each field is set only when the client sent the corresponding
// OpenAI field, so an absent field leaves the wire shape unchanged.
func applySamplingAndStop(out *anthropic.Request, req adapteropenai.ChatRequest) {
	if req.Temperature != nil {
		clamped := clampAnthropicTemperature(*req.Temperature)
		out.Temperature = &clamped
	}

	if req.TopP != nil {
		topP := *req.TopP
		out.TopP = &topP
	}

	if stop := parseStopSequences(req.Stop); len(stop) > 0 {
		out.StopSequences = stop
	}
}

// clampAnthropicTemperature clamps an OpenAI temperature into the [0,1]
// range Anthropic accepts. OpenAI allows up to 2.0, so an in-range
// OpenAI value above 1.0 would otherwise 400 at Anthropic.
func clampAnthropicTemperature(v float64) float64 {
	if v > anthropicTemperatureMax {
		return anthropicTemperatureMax
	}

	if v < anthropicTemperatureMin {
		return anthropicTemperatureMin
	}

	return v
}

// parseStopSequences parses the OpenAI stop field, which is a single
// string or an array of strings, into the []string shape Anthropic's
// stop_sequences expects. A null, absent, or malformed value yields nil
// so the caller omits stop_sequences entirely.
func parseStopSequences(raw json.RawMessage) []string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}

	if trimmed[0] == '"' {
		var single string
		if err := json.Unmarshal(raw, &single); err != nil {
			return nil
		}

		return []string{single}
	}

	if trimmed[0] == '[' {
		var many []string
		if err := json.Unmarshal(raw, &many); err != nil {
			return nil
		}

		return many
	}

	return nil
}

func requestedOutputTokens(req adapteropenai.ChatRequest) *int {
	if req.MaxOutputTokens != nil {
		return req.MaxOutputTokens
	}

	if req.MaxTokens != nil {
		return req.MaxTokens
	}

	return req.MaxComplTokens
}

func resolvedRequestFeatureVector(
	req anthropic.Request,
	wireProfile string,
	cfg BuildRequestConfig,
) anthropic.WireFlavorFeatureVector {
	requestClass := "main"
	if cfg.IsSubagent {
		requestClass = "subagent"
	}

	return anthropic.WireFlavorFeatureVector{
		ModelID:      strings.TrimSpace(req.Model),
		WireProfile:  strings.TrimSpace(wireProfile),
		RequestClass: requestClass,
		IsThreadContinuation: req.Thread != nil &&
			strings.TrimSpace(req.Thread.PreviousMessageID) != "",
		HasTools:            len(req.Tools) > 0,
		HasThinking:         req.Thinking != nil && req.Thinking.Type != thinkingTypeDisabled,
		HasStructuredOutput: req.OutputConfig != nil && len(req.OutputConfig.Format) > 0,
		IsSubagent:          cfg.IsSubagent,
	}
}

func stripSystemPrefix(system, prefix string) string {
	if prefix == "" || !strings.HasPrefix(system, prefix) {
		return system
	}

	out := strings.TrimPrefix(system, prefix)

	return strings.TrimPrefix(out, "\n\n")
}

func normalizePromptCacheTTL(ttl string) string {
	ttl = strings.TrimSpace(ttl)
	if ttl != "" && ttl != "5m" && ttl != "1h" {
		return ""
	}

	return ttl
}

func normalizePromptCacheScope(scope string) string {
	scope = strings.TrimSpace(scope)
	if scope != "" && scope != "global" && scope != "org" {
		return ""
	}

	return scope
}
