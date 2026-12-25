package adapter

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"goodkind.io/clyde/internal/adapter/ingresscontract"
	adaptermodel "goodkind.io/clyde/internal/adapter/model"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/gklog/correlation"
)

// applyBackendOverride keeps backend selection in the root adapter so request
// decode, model resolution, and final backend choice stay readable in one
// place before control passes to a backend package. Returns an *adapterError
// for unsupported overrides; callers should route the error through the
// adapter boundary (return it from an adapterHandler).
func (s *Server) applyBackendOverride(
	r *http.Request,
	req ChatRequest,
	resolved *adapterresolver.ResolvedRequest,
	reqID string,
) error {
	override := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Clyde-Backend")))
	if override == "" {
		return nil
	}

	original := resolved.Provider
	overrideBackend := adaptermodel.BackendID(override)
	switch overrideBackend {
	case BackendClaude,
		BackendAnthropic,
		BackendPassthroughOverride,
		BackendCodex,
		BackendAntigravity:
		resolved.Provider = overrideBackend
	default:
		return newAdapterError(
			adapterErrorUnsupportedBackend,
			"X-Clyde-Backend must be one of: anthropic, passthrough_override, codex, antigravity",
		)
	}

	attrs := []slog.Attr{
		slog.String("request_id", reqID),
		slog.String("alias", req.Model),
		slog.String("from", original.String()),
		slog.String("to", override),
	}
	attrs = append(attrs, correlation.AttrsFromContext(r.Context())...)
	s.log.LogAttrs(
		r.Context(),
		slog.LevelInfo,
		"adapter.backend.overridden",
		append([]slog.Attr{slog.String("concern", "adapter.chat.dispatch")}, attrs...)...,
	)

	return nil
}

// dispatchResolvedChat is the root-owned backend contract boundary. By the time
// execution reaches this method, the request has already been decoded,
// normalized, logged, and resolved to a backend.
func (s *Server) dispatchResolvedChat(
	w http.ResponseWriter,
	r *http.Request,
	req ChatRequest,
	effort string,
	reqID string,
	body []byte,
	ingressCtx ingresscontract.IngressContext,
	resolvedReq adapterresolver.ResolvedRequest,
) {
	attrs := []slog.Attr{
		slog.String("request_id", reqID),
		slog.String("alias", req.Model),
		slog.String("backend", resolvedReq.Provider.String()),
		slog.String("resolved_model", resolvedReq.Model),
		slog.String("effort", effort),
		slog.Bool("stream", req.Stream),
	}
	attrs = append(attrs, correlation.AttrsFromContext(r.Context())...)
	s.log.LogAttrs(
		r.Context(),
		slog.LevelInfo,
		"adapter.backend.dispatching",
		append([]slog.Attr{slog.String("concern", "adapter.chat.dispatch")}, attrs...)...,
	)

	// Passthrough is a raw HTTP forward, not an Execute(EventWriter)
	// provider: forwardPassthroughOverride generates its own request ID,
	// mutates and coerces the raw body, calls the upstream directly, and
	// writes the upstream response verbatim rather than emitting normalized
	// events onto a provider.EventWriter. It cannot satisfy the
	// Provider.Execute contract without contortion, so it stays as the one
	// explicit branch handled before the registry lookup.
	if resolvedReq.Provider == adapterresolver.ProviderPassthrough {
		if currentReply(r.Context()) != nil {
			var err error
			body, err = s.marshalForwardedChatHistory(r.Context(), body, req)
			if err != nil {
				s.respondAdapterError(
					w,
					r,
					adapterErrInternal("could not prepare forwarded chat history", err),
				)

				return
			}
		}

		s.forwardPassthroughOverride(w, r, &resolvedReq, body)

		return
	}

	// Canonicalize the resolved backend to the provider identity the
	// registry is keyed on. The anthropic provider serves both the claude
	// and anthropic backends (the model registry rewrites claude to
	// anthropic only under direct_oauth), so a BackendClaude resolution
	// without that rewrite must still resolve to the anthropic provider.
	provider, lookupAdapterErr := s.lookupResolvedProvider(&resolvedReq, req.Model)
	if lookupAdapterErr != nil {
		s.respondAdapterError(w, r, lookupAdapterErr)
		return
	}

	// TODO(BackendID dispatch): route by the looked-up provider's ID()
	// instead of unifying the execution path. The anthropic and codex
	// dispatch helpers carry genuinely provider-specific wrapping that a
	// single generic Execute path cannot absorb without behavior change:
	// the anthropic helper wraps the context with anthropic.WithRequestID,
	// owns its own headers-written stream-runerr finalize fallback, and
	// maps errors through anthropicProviderAdapterError; the codex helper
	// registers a parent egress session with per-attempt child hooks via
	// codexEgressContext, emits codex-specific completed/terminal telemetry,
	// and maps errors through codexProviderAdapterError plus context-window
	// classification. Unifying them belongs in a later phase.
	switch provider.ID() {
	case adapterresolver.ProviderAnthropic:
		s.dispatchAnthropicProvider(w, r, effort, reqID, resolvedReq)
	case adapterresolver.ProviderCodex:
		s.dispatchCodexProvider(w, r, req, reqID, ingressCtx, resolvedReq)
	case adapterresolver.ProviderAntigravity:
		s.dispatchAntigravityProvider(w, r, reqID, resolvedReq, provider)
	case BackendClaude, BackendPassthroughOverride:
		fallthrough
	default:
		s.respondAdapterError(w, r, unsupportedBackendError(&resolvedReq, req.Model))
	}
}

func (s *Server) lookupResolvedProvider(
	resolved *adapterresolver.ResolvedRequest,
	alias string,
) (adapterprovider.Provider, *adapterError) {
	lookupID, known := canonicalProviderID(resolved.Provider)
	if !known {
		return nil, unsupportedBackendError(resolved, alias)
	}

	provider, lookupErr := s.providerRegistry.Lookup(lookupID)
	if lookupErr != nil || provider == nil {
		return nil, upstreamUnavailableForProvider(lookupID, resolved, alias)
	}

	return provider, nil
}

// canonicalProviderID maps a resolved backend identity to the provider
// identity the registry is keyed on, and reports whether the backend
// belongs to a known provider family. BackendClaude and BackendAnthropic
// both map to ProviderAnthropic because the anthropic provider serves
// both. Codex and Antigravity each map to their own provider.
// The dispatcher handles passthrough before the registry lookup.
func canonicalProviderID(id adapterresolver.ProviderID) (adapterresolver.ProviderID, bool) {
	switch id {
	case BackendClaude, BackendAnthropic:
		return adapterresolver.ProviderAnthropic, true
	case BackendCodex:
		return adapterresolver.ProviderCodex, true
	case BackendAntigravity:
		return adapterresolver.ProviderAntigravity, true
	case BackendPassthroughOverride:
		// Passthrough is dispatched before this lookup; treat it as unknown
		// here so a stray passthrough id cannot reach the provider switch.
		return id, false
	}

	return id, false
}

// unsupportedBackendError builds the typed unsupported-backend adapter
// error the dispatcher returns when the resolver produced no usable
// provider mapping or the resolved backend is not a known provider
// family. The message and code match the arms the previous switch
// produced.
func unsupportedBackendError(
	resolved *adapterresolver.ResolvedRequest,
	alias string,
) *adapterError {
	err := newAdapterError(
		adapterErrorUnsupportedBackend,
		fmt.Sprintf(
			"model resolved to unsupported backend %s; configure "+
				"anthropic, codex, antigravity, or passthrough_override explicitly",
			resolved.Provider,
		),
	)
	err.Backend = resolved.Provider.String()
	err.ModelAlias = alias

	return err
}

// upstreamUnavailableForProvider builds the typed upstream-unavailable
// adapter error for a known provider family whose provider is not
// registered (or registered as nil), meaning the upstream is not enabled
// in config. The provider-scoped message matches what the previous
// per-backend arms produced.
func upstreamUnavailableForProvider(
	id adapterresolver.ProviderID,
	resolved *adapterresolver.ResolvedRequest,
	alias string,
) *adapterError {
	message := "backend " + id.String() + " is not enabled"
	provider := id.String()
	switch id {
	case adapterresolver.ProviderAnthropic:
		message = "anthropic backend is not enabled in [adapter]"
		provider = "anthropic"
	case adapterresolver.ProviderCodex:
		message = "codex backend is not enabled in [adapter.codex]"
		provider = adapterresolver.ProviderCodex.String()
	case adapterresolver.ProviderAntigravity:
		message = "antigravity backend is not enabled in [adapter.antigravity]"
	case BackendClaude, BackendPassthroughOverride:
	}

	err := newAdapterError(adapterErrorUpstreamUnavailable, message)
	err.Provider = provider
	err.Backend = resolved.Provider.String()
	err.ModelAlias = alias

	return err
}
