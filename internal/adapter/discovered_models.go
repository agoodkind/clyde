package adapter

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"goodkind.io/clyde/internal/adapter/modeldiscovery"
	"goodkind.io/clyde/internal/slogger"
)

var errModelDiscoveryUnavailable = errors.New("adapter model discovery unavailable")

type upstreamModelLister interface {
	modeldiscovery.Lister
	URL() string
}

type modelCatalog struct {
	mu             sync.Mutex
	configRegistry *Registry
	discovered     []modeldiscovery.Model
	lister         upstreamModelLister
	provider       string
}

func newModelCatalog() *modelCatalog {
	return &modelCatalog{
		mu:             sync.Mutex{},
		configRegistry: nil,
		discovered:     nil,
		lister:         nil,
		provider:       "",
	}
}

// ModelDiscoveryEnabled reports whether an enabled provider lists models.
//
// The daemon starts the model discovery worker only when this returns true.
//
// Results:
//   - true: an enabled provider registered a model lister.
//   - false: no enabled provider lists models.
func (s *Server) ModelDiscoveryEnabled() bool {
	return s.catalog.lister != nil
}

// ListModels asks the enabled upstream provider which models the account
// offers.
//
// The call registers with the adapter egress registry, and a daemon drain
// cancels it.
//
// Results:
//   - models: one entry per upstream model.
//   - error: no provider lists models, or the upstream call failed.
func (s *Server) ListModels(ctx context.Context) ([]modeldiscovery.Model, error) {
	lister := s.catalog.lister
	if lister == nil {
		s.log.WarnContext(
			ctx,
			"adapter.models.list_unavailable",
			"concern",
			slogger.ConcernAdapterModelsCatalog,
		)

		return nil, errModelDiscoveryUnavailable
	}

	trackedCtx, _, release := registerEgress(
		ctx,
		s.egressRegistry,
		egressSessionKindHTTP,
		EgressMeta{
			Provider:          s.catalog.provider,
			UpstreamURL:       lister.URL(),
			UpstreamRequestID: "",
			AttemptNo:         0,
			ParentRequestID:   "",
		},
	)
	defer release("model_discovery_done")

	models, err := lister.ListModels(trackedCtx)
	if err != nil {
		s.log.WarnContext(
			ctx,
			"adapter.models.list_failed",
			"concern",
			slogger.ConcernAdapterModelsCatalog,
			"provider",
			s.catalog.provider,
			"err",
			err,
		)

		return nil, fmt.Errorf("list %s models: %w", s.catalog.provider, err)
	}

	return models, nil
}

// SetDiscoveredModels stores the latest upstream model snapshot.
//
// It rebuilds the model registry from the config registry and the snapshot,
// and a later ApplyConfig keeps the snapshot.
//
// Registry names for each model M:
//   - M and M[1m] use the default effort.
//   - M-<effort> binds that effort.
func (s *Server) SetDiscoveredModels(models []modeldiscovery.Model) {
	s.catalog.mu.Lock()
	defer s.catalog.mu.Unlock()

	s.catalog.discovered = slices.Clone(models)
	s.rebuildRegistry()
	s.log.Info(
		"adapter.models.discovery_applied",
		"concern",
		slogger.ConcernAdapterModelsCatalog,
		"component",
		"adapter",
		"count",
		len(models),
	)
}

func (s *Server) setConfigRegistry(registry *Registry) {
	s.catalog.mu.Lock()
	defer s.catalog.mu.Unlock()

	s.catalog.configRegistry = registry
	s.rebuildRegistry()
}

func (s *Server) rebuildRegistry() {
	s.registry.Store(s.catalog.configRegistry.WithDiscovered(s.catalog.discovered))
}
