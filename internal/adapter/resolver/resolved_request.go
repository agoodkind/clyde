package resolver

import (
	adaptercursor "goodkind.io/clyde/internal/adapter/cursor"
	"goodkind.io/clyde/internal/adapter/ingresscontract"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/gklog/correlation"
)

// ContextBudget describes the advertised token budget for a resolved
// request. All three fields are informational. Upstream enforces the
// real limit. Zero values mean the family did not declare a budget;
// the provider then relies on upstream defaults.
type ContextBudget struct {
	InputTokens  int
	OutputTokens int
	TotalTokens  int
}

// ResolvedRequest is the typed object that flows from the resolver
// into the dispatcher and on to the per-provider implementations. It
// carries:
//
//   - the Cursor product translation (Cursor) so providers can read
//     the conversation key, request id, and tool-presence flags;
//   - the decoded OpenAI wire request (OpenAI) so providers can build
//     their upstream request without re-decoding;
//   - the resolved model identity (Provider, Family, Model, Effort,
//     Verbosity, ContextBudget) that the dispatcher uses to look up
//     the right provider and that the provider uses to populate its
//     wire payload;
//   - the adapter-generated request id (RequestID), when the HTTP
//     boundary has one, for cross-layer logging and upstream request
//     correlation.
//
// Every field is typed. There is no any, no interface{}, no
// map[string]any.
type ResolvedRequest struct {
	Provider               ProviderID
	Family                 string
	Model                  string
	Effort                 Effort
	WireEffort             Effort
	WireModelEncodesEffort bool
	ThinkingLevel          string
	Verbosity              string
	ContextBudget          ContextBudget
	RequestID              string
	Correlation            correlation.Context
	Agents                 ingresscontract.AgentContext
	// Thinking carries the model registry's thinking mode for this
	// alias as a typed string ("enabled", "adaptive", "disabled", or
	// empty when not applicable). Per-provider dispatch reads this to
	// populate the upstream wire request. Empty means leave thinking
	// unset on the upstream call.
	Thinking string
	// ThinkingBudgetTokens is the explicit budget from the selected thinking
	// profile. A zero value means the resolved mode does not use a budget.
	ThinkingBudgetTokens int
	// Instructions carries any provider-neutral model instructions the
	// resolver lifted from the resolved model data. Providers map this
	// into their native instruction or system field shapes.
	Instructions string
	// SyntheticThinkingStyle overrides the adapter setting for Cursor BYOK chat.
	SyntheticThinkingStyle config.SyntheticThinkingStyle
	// Efforts is the list of allowed effort tiers an exact profile declared.
	// Wildcard routes leave it empty because their capabilities are unknown.
	Efforts []string
	// Alias is the public alias the client sent, before normalization.
	// Carried for capability reports and cross-layer logging that need
	// the caller-facing model name rather than the resolved snapshot.
	Alias string
	// SupportsTools mirrors the family's declared tool capability. Used
	// by capability reports; per-provider dispatch does not gate on it.
	SupportsTools bool
	// SupportsVision mirrors the family's declared vision capability.
	// Used by capability reports; per-provider dispatch does not gate on
	// it.
	SupportsVision bool
	// ToolsCapability is nil for wildcard models with unknown capabilities.
	ToolsCapability *bool
	// VisionCapability is nil for wildcard models with unknown capabilities.
	VisionCapability *bool
	// ThinkingModes enumerates the allowed thinking values the family
	// declared for this alias. Distinct from Thinking, which is the
	// single bound mode for the request.
	ThinkingModes []string
	// MaxOutputTokens caps the family's output tokens. Carried alongside
	// ContextBudget.OutputTokens during the shadow-run; a later phase
	// dedups the two.
	MaxOutputTokens int
	// HasEffortOutputLimit distinguishes an explicit effort limit from the profile maximum.
	HasEffortOutputLimit bool
	// PassthroughOverrideName names an entry in the adapter's passthrough
	// override table. Set only when the backend is passthrough_override
	// and a named override applies.
	PassthroughOverrideName string
	// PassthroughOverride is the named override snapshot selected during
	// resolution. It stays stable if a later hot apply replaces the registry.
	PassthroughOverride config.AdapterPassthroughOverride
	// OpenAICompatPassthrough carries the inline configured upstream used
	// for passthrough_override when no named override applies. Empty
	// fields mean no inline passthrough was configured.
	OpenAICompatPassthrough config.AdapterOpenAICompatPassthrough
	// TransportLimits carries profile-specific effective context limits.
	TransportLimits map[config.AdapterModelTransport]int
	// WireProfile identifies an exact learned Anthropic wire baseline.
	WireProfile string
	// Pricing carries the exact model's configured local rates.
	Pricing config.AdapterModelPricing

	Cursor adaptercursor.Request
	OpenAI adapteropenai.ChatRequest
	// Responses preserves the original typed CreateResponse request for the
	// provider preparation boundary introduced in Task 2B.
	Responses       *adapteropenai.ResponsesRequest
	ResponsesFields adapteropenai.ResponsesFieldSet
}

// Valid reports whether the ResolvedRequest is well-formed enough for
// dispatch. The check is intentionally minimal. The dispatcher and
// providers do their own per-call validation.
func (r ResolvedRequest) Valid() bool {
	return r.Provider.Valid() && r.Effort.Valid() && r.Model != ""
}

// ProviderEffort returns the configured provider wire value. Requests built
// directly in tests or internal callers retain identity behavior when no
// separate wire value was resolved. When the selected wire model ID encodes the
// effort, ProviderEffort returns EffortUnset so providers do not send a
// conflicting effort parameter.
func (r ResolvedRequest) ProviderEffort() Effort {
	if r.WireModelEncodesEffort {
		return EffortUnset
	}

	if r.WireEffort != EffortUnset {
		return r.WireEffort
	}

	return r.Effort
}
