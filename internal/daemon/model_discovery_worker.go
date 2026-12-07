package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"goodkind.io/clyde/internal/adapter/modeldiscovery"
	"goodkind.io/clyde/internal/livetrack"
	"goodkind.io/clyde/internal/slogger"
)

const (
	modelDiscoveryInterval     = 30 * time.Minute
	modelDiscoveryHookName     = "adapter.model-discovery"
	modelDiscoveryConcern      = slogger.ConcernAdapterModelsCatalog
	modelDiscoverySubcomponent = "model_discovery"
)

var errModelDiscoveryPanic = errors.New("model discovery panic")

type discoveredModelSink interface {
	SetDiscoveredModels(models []modeldiscovery.Model)
}

type adapterModelDiscovery interface {
	modeldiscovery.Lister
	discoveredModelSink
	ModelDiscoveryEnabled() bool
}

type modelDiscoveryWorker struct {
	lister   modeldiscovery.Lister
	sink     discoveredModelSink
	interval time.Duration
	now      func() time.Time
	ticker   func(interval time.Duration) (<-chan time.Time, func())
	log      *slog.Logger
}

func newModelDiscoveryWorker(
	lister modeldiscovery.Lister,
	sink discoveredModelSink,
	log *slog.Logger,
) *modelDiscoveryWorker {
	return &modelDiscoveryWorker{
		lister:   lister,
		sink:     sink,
		interval: modelDiscoveryInterval,
		now:      time.Now,
		ticker:   systemTicker,
		log:      log,
	}
}

func systemTicker(interval time.Duration) (<-chan time.Time, func()) {
	ticker := time.NewTicker(interval)

	return ticker.C, ticker.Stop
}

func startAdapterModelDiscovery(
	ctx context.Context,
	log *slog.Logger,
	group *livetrack.Group,
	server adapterModelDiscovery,
) {
	if !server.ModelDiscoveryEnabled() {
		return
	}

	newModelDiscoveryWorker(server, server, log).start(ctx, group)
}

func (w *modelDiscoveryWorker) start(
	ctx context.Context,
	group *livetrack.Group,
) <-chan struct{} {
	if group == nil {
		return nil
	}

	workerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	group.AddHookBefore(
		livetrack.PhaseWorkers,
		modelDiscoveryHookName,
		func(stopCtx context.Context) error {
			cancel()
			select {
			case <-done:
				return nil
			case <-stopCtx.Done():
				w.log.WarnContext(
					stopCtx,
					"adapter.models.discovery_stop_timeout",
					"concern",
					modelDiscoveryConcern,
					"component",
					"daemon",
					"subcomponent",
					modelDiscoverySubcomponent,
					"err",
					stopCtx.Err(),
				)

				return fmt.Errorf("wait for model discovery worker: %w", stopCtx.Err())
			}
		},
	)

	go func() {
		defer close(done)
		defer func() {
			if recovered := recover(); recovered != nil {
				w.log.ErrorContext(
					workerCtx,
					"adapter.models.discovery_panic",
					"concern",
					modelDiscoveryConcern,
					"component",
					"daemon",
					"subcomponent",
					modelDiscoverySubcomponent,
					"err",
					fmt.Errorf("%w: %v", errModelDiscoveryPanic, recovered),
				)
			}
		}()
		w.run(workerCtx)
	}()

	return done
}

func (w *modelDiscoveryWorker) run(ctx context.Context) {
	w.runPass(ctx)

	ticks, stop := w.ticker(w.interval)
	defer stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			w.runPass(ctx)
		}
	}
}

func (w *modelDiscoveryWorker) runPass(ctx context.Context) {
	started := w.now()

	models, err := w.lister.ListModels(ctx)
	if err != nil {
		w.log.WarnContext(
			ctx,
			"adapter.models.discovery_failed",
			"concern",
			modelDiscoveryConcern,
			"component",
			"daemon",
			"subcomponent",
			modelDiscoverySubcomponent,
			"duration_ms",
			w.now().Sub(started).Milliseconds(),
			"err",
			err,
		)

		return
	}

	w.sink.SetDiscoveredModels(models)
	w.log.DebugContext(
		ctx,
		"adapter.models.discovery_completed",
		"concern",
		modelDiscoveryConcern,
		"component",
		"daemon",
		"subcomponent",
		modelDiscoverySubcomponent,
		"count",
		len(models),
		"duration_ms",
		w.now().Sub(started).Milliseconds(),
	)
}
