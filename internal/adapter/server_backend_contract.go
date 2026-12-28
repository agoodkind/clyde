package adapter

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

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
	if !overrideBackend.Valid() {
		return newAdapterError(
			adapterErrorUnsupportedBackend,
			"X-Clyde-Backend must be one of: anthropic, passthrough_override, codex, antigravity",
		)
	}

	resolved.Provider = overrideBackend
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
		slog.LevelDebug,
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
	route, lookupAdapterErr := s.lookupResolvedProvider(&resolvedReq, req.Model)
	if lookupAdapterErr != nil {
		s.respondAdapterError(w, r, lookupAdapterErr)
		return
	}

	route.Dispatch.DispatchChat(w, r, route.Provider, reqID, resolvedReq)
}

func (s *Server) lookupResolvedProvider(
	resolved *adapterresolver.ResolvedRequest,
	alias string,
) (adapterprovider.Route[dispatchContract], *adapterError) {
	lookupID, known := canonicalProviderID(resolved.Provider)
	if !known {
		return adapterprovider.Route[dispatchContract]{}, unsupportedBackendError(resolved, alias)
	}

	if s.providerRegistry == nil {
		return adapterprovider.Route[dispatchContract]{}, upstreamUnavailableForProvider(
			lookupID,
			resolved,
			alias,
		)
	}

	route, lookupErr := s.providerRegistry.LookupRoute(lookupID)
	if lookupErr != nil || route.Provider == nil || route.Dispatch == nil {
		return adapterprovider.Route[dispatchContract]{}, upstreamUnavailableForProvider(
			lookupID,
			resolved,
			alias,
		)
	}

	return route, nil
}

func (s *Server) providerPath(id adapterresolver.ProviderID) string {
	key, known := canonicalProviderID(id)
	if !known || s.providerRegistry == nil {
		return ""
	}

	route, err := s.providerRegistry.LookupRoute(key)
	if err != nil || route.Dispatch == nil {
		return ""
	}

	return route.Dispatch.ProviderPath()
}

// The legacy Claude alias uses the Anthropic registration.
// Raw passthrough requests bypass the provider registry.
func canonicalProviderID(id adapterresolver.ProviderID) (adapterresolver.ProviderID, bool) {
	if id == BackendClaude {
		return adapterresolver.ProviderAnthropic, true
	}

	return id, id.Valid() && id != BackendPassthroughOverride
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

func upstreamUnavailableForProvider(
	id adapterresolver.ProviderID,
	resolved *adapterresolver.ResolvedRequest,
	alias string,
) *adapterError {
	message := fmt.Sprintf("%s backend is not enabled in [adapter.%s]", id, id)

	err := newAdapterError(adapterErrorUpstreamUnavailable, message)
	err.Provider = id.String()
	err.Backend = resolved.Provider.String()
	err.ModelAlias = alias

	return err
}
