package resolver

import (
	"fmt"
	"log/slog"
	"maps"

	adaptermodel "goodkind.io/clyde/internal/adapter/model"
	"goodkind.io/clyde/internal/config"
)

// ModelRegistryAdapter wraps the existing model.Registry so it satisfies
// the resolver's ModelRegistry interface. It is the production binding
// between the resolver and the existing per-alias resolution logic.
//
// The adapter performs no IO. It calls model.Registry.Resolve and
// projects the returned model.ResolvedAlias into the resolver's typed
// ResolvedModelView. Only the fields the resolver needs are copied;
// everything else stays on the underlying ResolvedAlias and is
// available via downstream code paths that still consume the existing
// type.
type ModelRegistryAdapter struct {
	inner *adaptermodel.Registry
}

// NewModelRegistryAdapter binds an existing model.Registry to the resolver.
//
// A nil inner registry is allowed at construction so call sites can wire the
// adapter early. Resolve returns ErrUnresolvedProvider if invoked while the
// inner registry is nil.
//
// Results:
//   - adapter: ModelRegistryAdapter backed by inner.
func NewModelRegistryAdapter(inner *adaptermodel.Registry) *ModelRegistryAdapter {
	return &ModelRegistryAdapter{inner: inner}
}

// Resolve resolves one model alias and projects it into a ResolvedModelView.
//
// Callers supply the ingress surface, alias name, and requested effort tier.
// Configured reasoning_effort_wire_values remain populated in ThinkingLevel
// even when effort_wire_models selects an effort-specific wire model.
//
// Results:
//   - view: ResolvedModelView for the selected backend, model, and effort.
//   - error: ErrUnresolvedProvider, InvalidRequestError, or registry error.
func (a *ModelRegistryAdapter) Resolve(
	surface IngressSurface,
	alias string,
	reqEffort string,
) (ResolvedModelView, error) {
	if a == nil || a.inner == nil {
		return ResolvedModelView{}, ErrUnresolvedProvider
	}

	resolved, effort, err := a.inner.Resolve(surface, alias, reqEffort)
	if err != nil {
		slog.Warn(
			"adapter.resolver.bridge_resolve_failed",
			"concern",
			"adapter.models.resolve",
			"alias",
			alias,
			"err",
			err,
		)
		if kind, ok := adaptermodel.ResolveErrorKindOf(err); ok &&
			kind == adaptermodel.ResolveErrorInvalidRequest {
			return ResolvedModelView{}, &InvalidRequestError{message: err.Error(), cause: err}
		}

		return ResolvedModelView{}, fmt.Errorf("resolve model alias %s: %w", alias, err)
	}

	provider := resolved.Backend
	wireModelEncodesEffort := len(resolved.EffortWireModels) > 0
	parsedEffort, _ := ParseEffort(effort)
	parsedWireEffort, _ := ParseEffort(resolved.WireEffort)
	thinkingLevel := resolved.EffortWireValues[effort]
	_, hasEffortOutputLimit := resolved.EffortMaxOutputTokens[config.AdapterReasoningEffort(effort)]
	if wireModelEncodesEffort {
		parsedWireEffort = EffortUnset
	} else if parsedWireEffort == EffortUnset {
		parsedWireEffort = parsedEffort
	}

	family := resolved.Profile
	if family == "" {
		family = resolved.WireModel
	}

	return ResolvedModelView{
		Provider:                provider,
		Family:                  family,
		Model:                   resolved.WireModel,
		Effort:                  parsedEffort,
		WireEffort:              parsedWireEffort,
		WireModelEncodesEffort:  wireModelEncodesEffort,
		ThinkingLevel:           thinkingLevel,
		Context:                 resolved.Context,
		MaxOutputTokens:         resolved.MaxOutputTokens,
		HasEffortOutputLimit:    hasEffortOutputLimit,
		Thinking:                resolved.Thinking,
		ThinkingBudgetTokens:    resolved.ThinkingBudgetTokens,
		Instructions:            resolved.Instructions,
		SyntheticThinkingStyle:  resolved.SyntheticThinkingStyle,
		Efforts:                 resolved.Efforts,
		Alias:                   resolved.Alias,
		SupportsTools:           resolved.SupportsTools,
		SupportsVision:          resolved.SupportsVision,
		ToolsCapability:         resolved.ToolsCapability,
		VisionCapability:        resolved.VisionCapability,
		ThinkingModes:           resolved.ThinkingModes,
		PassthroughOverrideName: resolved.PassthroughOverride,
		PassthroughOverride:     resolved.PassthroughConfig,
		OpenAICompatPassthrough: resolved.OpenAICompatPassthrough,
		TransportLimits:         maps.Clone(resolved.TransportLimits),
		WireProfile:             resolved.WireProfile,
		Pricing:                 resolved.Pricing,
	}, nil
}
