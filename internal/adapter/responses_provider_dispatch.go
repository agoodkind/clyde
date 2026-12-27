package adapter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
)

// preparedResponsesProvider keeps execution independent of provider wire types.
type preparedResponsesProvider struct {
	provider          adapterresolver.ProviderID
	path              string
	beginOnFirstEvent bool
	run               adapterprovider.Execution
}

type replayProvider interface {
	ExecuteWithReplay(
		ctx context.Context,
		req adapterresolver.ResolvedRequest,
		writer adapterprovider.EventWriter,
	) (adapterprovider.Result, error)
}

func (s *Server) prepareResponsesProvider(
	request *http.Request,
	req *adapterresolver.ResolvedRequest,
) (preparedResponsesProvider, error) {
	ctx := request.Context()
	route, failure := s.lookupResolvedProvider(req, resolvedRequestAlias(req))
	if failure != nil {
		return preparedResponsesProvider{}, failure
	}

	backend := route.Provider
	replay, useReplay := backend.(replayProvider)
	if useReplay {
		if err := s.prepareResponsesReplay(request, req); err != nil {
			return preparedResponsesProvider{}, adapterErrInternal(
				"could not prepare tool replay",
				err,
			)
		}
	}

	resolved := *req
	prepared := preparedResponsesProvider{
		provider:          backend.ID(),
		path:              route.Dispatch.ProviderPath(),
		beginOnFirstEvent: true,
		run:               nil,
	}
	if builder, ok := backend.(adapterprovider.Preparer); ok {
		run, err := builder.PrepareExecution(ctx, resolved)
		if err != nil {
			return preparedResponsesProvider{}, s.responsesProviderError(
				ctx,
				"prepare",
				backend.ID(),
				err,
			)
		}

		prepared.run = run
		prepared.beginOnFirstEvent = false

		return prepared, nil
	}

	prepared.run = func(ctx context.Context, w adapterprovider.EventWriter) (
		adapterprovider.Result,
		error,
	) {
		if useReplay {
			return replay.ExecuteWithReplay(ctx, resolved, w)
		}

		return backend.Execute(ctx, resolved, w)
	}

	return prepared, nil
}

func (p preparedResponsesProvider) execute(
	ctx context.Context,
	w adapterprovider.EventWriter,
	s *Server,
) (adapterprovider.Result, error) {
	result, err := p.run(ctx, w)
	if err != nil {
		return result, s.responsesProviderError(ctx, "execute", p.provider, err)
	}

	return result, nil
}

func (s *Server) responsesProviderError(
	ctx context.Context,
	stage string,
	providerID adapterresolver.ProviderID,
	err error,
) error {
	if s.log != nil {
		s.log.LogAttrs(
			ctx,
			slog.LevelWarn,
			"adapter.responses.provider_failed",
			slog.String("concern", "adapter.providers.responses"),
			slog.String("stage", stage),
			slog.String("provider", providerID.String()),
			slog.String("error_type", fmt.Sprintf("%T", err)),
		)
	}

	return err
}

func (s *Server) classifyProviderError(
	resolved adapterresolver.ResolvedRequest,
	err error,
) *adapterError {
	if mapped, ok := errors.AsType[*adapterError](err); ok {
		return mapped
	}

	route, failure := s.lookupResolvedProvider(&resolved, resolvedRequestAlias(&resolved))

	var aerr *adapterError
	if failure == nil {
		aerr = route.Dispatch.Classify(err)
	} else {
		aerr = mapUpstreamForFamily(
			adapterRouteOpenAI,
			resolved.Provider.String(),
			0,
			upstreamClassServerError,
			"",
			err.Error(),
		)
	}

	aerr.Backend = resolved.Provider.String()
	aerr.ModelAlias = resolvedRequestAlias(&resolved)
	aerr.ResolvedModelName = resolved.Model
	aerr.Cause = err

	return aerr
}

// Providers opt in when validation and retries use projected messages alone.
type projectedResponsesProvider interface {
	AcceptsProjectedResponses() bool
}

func (s *Server) canStreamResponses(id adapterresolver.ProviderID) bool {
	backend, err := s.providerRegistry.Lookup(id)
	if err != nil {
		return false
	}

	projected, ok := backend.(projectedResponsesProvider)

	return ok && projected.AcceptsProjectedResponses()
}
