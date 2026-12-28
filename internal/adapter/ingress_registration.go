package adapter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"

	adapteranthropic "goodkind.io/clyde/internal/adapter/anthropic"
	"goodkind.io/clyde/internal/adapter/antigravity"
	antigravitycli "goodkind.io/clyde/internal/adapter/antigravity/clidriver"
	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	adaptercursor "goodkind.io/clyde/internal/adapter/cursor"
	"goodkind.io/clyde/internal/adapter/errcontract"
	"goodkind.io/clyde/internal/adapter/ingresscontract"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/slogger"
)

// newServerIngress builds a fresh ingress contract owned by one adapter
// Server. The Cursor ingress carries a per-daemon ChatIdentityResolver
// holding branch/fork state, so each Server must own its own instance:
// the package-level defaultIngressRegistry is a single shared instance,
// and two Servers in one process (every parallel test, or any future
// multi-tenant case) would otherwise cross-pollute that branch state and
// drop fork-detection events. The global registry stays for stateless
// boundary lookups (header/body translation) that hold no resolver
// state. This file is the composition root, the only depth-1 adapter
// file allowed to construct a vendor ingress type.
func newServerIngress() ingresscontract.IngressContract {
	return adaptercursor.NewIngress()
}

// init wires canonical vendor implementations into package-level
// registries. This file is the adapter composition root: it is the
// only file under internal/adapter at depth 1 that imports vendor
// packages for ingress and backend-facet registration. The dispatcher
// and request logger hold no vendor facet import and construct no
// vendor facet type.
//
// Vendor packages expose
// RegisterIngress(ingresscontract.IngressRegistrar) so this file can
// register Cursor without speaking Cursor's request-shape conventions.
func init() {
	defaultIngressRegistry.responses = adaptercodex.TranslateResponses
	adaptercursor.RegisterIngress(defaultIngressRegistry)
	adaptercodex.RegisterBackendFacet(defaultBackendFacetRegistry)
	adapteranthropic.RegisterBackendFacet(defaultBackendFacetRegistry)
	antigravity.RegisterBackendFacet(defaultBackendFacetRegistry)
}

type dispatchContract interface {
	adapterprovider.Dispatch
	DispatchChat(
		writer http.ResponseWriter,
		request *http.Request,
		backend adapterprovider.Provider,
		requestID string,
		resolved adapterresolver.ResolvedRequest,
	)
	Classify(err error) *adapterError
}

type providerDispatch struct {
	chat func(
		http.ResponseWriter,
		*http.Request,
		adapterprovider.Provider,
		string,
		adapterresolver.ResolvedRequest,
	)
	classify func(error) *adapterError
	path     string
}

func (d providerDispatch) ProviderPath() string { return d.path }

func (d providerDispatch) DispatchChat(
	writer http.ResponseWriter,
	request *http.Request,
	backend adapterprovider.Provider,
	requestID string,
	resolved adapterresolver.ResolvedRequest,
) {
	d.chat(writer, request, backend, requestID, resolved)
}

func (d providerDispatch) Classify(err error) *adapterError {
	return d.classify(err)
}

type cliDispatch struct {
	dispatchContract
}

func (cliDispatch) ProviderPath() string {
	return string(config.AdapterTransportCLI)
}

type providerExecution func(
	context.Context,
	adapterresolver.ResolvedRequest,
	adapterprovider.Provider,
	adapterprovider.EventWriter,
) (adapterprovider.Result, error)

// The direct transport uses account failover and tool signatures.
type antigravityBackend struct {
	*antigravity.Provider

	run    providerExecution
	replay providerExecution
}

func (b *antigravityBackend) Execute(
	ctx context.Context,
	req adapterresolver.ResolvedRequest,
	writer adapterprovider.EventWriter,
) (adapterprovider.Result, error) {
	return b.run(ctx, req, b.Provider, writer)
}

func (b *antigravityBackend) ExecuteWithReplay(
	ctx context.Context,
	req adapterresolver.ResolvedRequest,
	writer adapterprovider.EventWriter,
) (adapterprovider.Result, error) {
	return b.replay(ctx, req, b, writer)
}

func (s *Server) registerAntigravityProvider(ctx context.Context) error {
	logger := slogger.WithConcern(s.log, slogger.ConcernAdapterProviderAntigravity)
	dispatch := providerDispatch{
		chat:     s.dispatchAntigravityProvider,
		classify: antigravityProviderAdapterError,
		path:     "oauth",
	}

	if s.cfg.Antigravity.ResolvedTransport() == config.AdapterTransportCLI {
		driver, err := antigravitycli.NewDriver(antigravitycli.DriverDeps{
			Config:      s.cfg.Antigravity,
			Supervisor:  s.cliSupervisor,
			Group:       s.cliGroup,
			Logger:      logger,
			SpawnClient: nil,
		})
		if err != nil {
			s.log.WarnContext(ctx, "adapter.antigravity.cli_register_failed", "err", err)

			return fmt.Errorf("register Antigravity CLI driver: %w", err)
		}

		s.registerBackend(ctx, driver, dispatch)

		return nil
	}

	backend, err := antigravity.NewProvider(
		adapterprovider.Deps{
			Config:     s.cfg,
			Auth:       s.deps.authForProvider(adapterresolver.ProviderAntigravity),
			Logger:     logger,
			HTTPClient: s.httpClient,
			Telemetry:  nil,
			Now:        nil,
		},
		antigravity.WithCaptureStore(s.deps.CaptureStore),
		antigravity.WithReplies(s.deps.ReplyStore),
		antigravity.WithKeepAlives(s.cliGroup),
	)
	if err != nil {
		s.log.WarnContext(ctx, "adapter.antigravity.register_failed", "err", err)

		return fmt.Errorf("register Antigravity provider: %w", err)
	}

	registered := &antigravityBackend{
		Provider: backend,
		run:      s.trackedHTTPExecution(s.cfg.Antigravity.ResolvedBaseURL(), dispatch.classify),
		replay:   s.executeResponsesWithReplay,
	}
	s.registerBackend(ctx, registered, dispatch)

	return nil
}

func antigravityProviderAdapterError(err error) *adapterError {
	provider := adapterresolver.ProviderAntigravity.String()
	var typed *antigravity.UpstreamError
	var invalid *antigravity.InvalidRequestError
	var refresh *antigravity.AuthRefreshError

	var mapped *adapterError
	switch {
	case errors.As(err, &typed):
		mapped = mapUpstreamForFamily(
			adapterRouteOpenAI,
			provider,
			typed.Status,
			typed.Class,
			typed.Code,
			typed.Message,
		)
		seconds := int(math.Ceil(typed.RetryAfter.Seconds()))
		if seconds > 0 || typed.Quota != nil {
			mapped.Original = &errcontract.UpstreamDetails{
				Message:    "",
				Code:       "",
				Param:      "",
				RetryAfter: "",
				Quota:      typed.Quota,
			}
			if seconds > 0 {
				mapped.Original.RetryAfter = strconv.Itoa(seconds)
			}
		}
	case errors.As(err, &invalid):
		mapped = adapterErrInvalidRequest(invalid.Error(), err)
	case errors.As(err, &refresh) && refresh.Permanent:
		mapped = mapUpstreamForFamily(
			adapterRouteOpenAI,
			provider,
			0,
			upstreamClassAuth,
			refresh.Code,
			refresh.Error(),
		)
	default:
		mapped = adapterErrUpstreamFailed(provider, err.Error(), err)
	}

	mapped.Provider = provider
	mapped.Cause = err

	return mapped
}

// resolveCursorChatRequest is the registration-root indirection that
// hides the cursor.Request type from every other depth-1 adapter
// file. The dispatcher calls this helper to get a typed
// resolver.ResolvedRequest for an OpenAI-shaped chat request without
// importing adaptercursor. Future ingress vendors fold their typed
// resolver entry-point into this same registration root file.
func resolveCursorChatRequest(
	surface adapterresolver.IngressSurface,
	req ChatRequest,
	registry adapterresolver.ModelRegistry,
) (adapterresolver.ResolvedRequest, error) {
	cursorReq := adaptercursor.TranslateRequest(req)
	resolved, err := adapterresolver.Resolve(surface, cursorReq, registry)
	if err != nil {
		slog.Warn(
			"adapter: resolve cursor chat request failed",
			slog.String("concern", "adapter.chat.preflight"),
			slog.String("model", cursorReq.OpenAI.Model),
			slog.String("normalized_model", cursorReq.NormalizedModel),
			slog.String("err", err.Error()),
		)

		return resolved, fmt.Errorf("adapter: resolve cursor chat request: %w", err)
	}

	return resolved, nil
}

// resolveResponsesRequest leaves generic OpenAI Responses requests untouched.
// Cursor translation is applied only when the listener explicitly selected
// Cursor ingress; generic OpenAI metadata must not mutate model identity.
func resolveResponsesRequest(
	surface adapterresolver.IngressSurface,
	req ChatRequest,
	registry adapterresolver.ModelRegistry,
) (adapterresolver.ResolvedRequest, error) {
	if surface == adapterresolver.IngressCursor {
		return resolveCursorChatRequest(surface, req, registry)
	}

	resolved, err := adapterresolver.Resolve(
		surface,
		adaptercursor.NewUntranslatedRequest(req),
		registry,
	)
	if err != nil {
		slog.Warn(
			"adapter: resolve generic OpenAI Responses request failed",
			slog.String("concern", "adapter.chat.preflight"),
			slog.String("model", req.Model),
			slog.String("err", err.Error()),
		)

		return adapterresolver.ResolvedRequest{}, fmt.Errorf(
			"resolve generic OpenAI Responses request: %w",
			err,
		)
	}

	return resolved, nil
}
