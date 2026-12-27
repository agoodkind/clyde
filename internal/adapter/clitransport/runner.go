package clitransport

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
)

// Session identifies the worker that owns a temporary conversation.
type Session[W Worker] interface {
	Conversation
	Worker() W
}

// WorkerFactory selects an identity and starts a worker only on a pool miss.
type WorkerFactory[W Worker] struct {
	Identity string
	Start    func(context.Context) (W, error)
}

// Runner coordinates one provider's workers and temporary conversations.
type Runner[W Worker, S Session[W]] struct {
	workers *Pool[W]
	timeout time.Duration
	factory func(context.Context) (WorkerFactory[W], error)
	cache   Conversations[S]
}

// NewRunner binds a worker pool and identity lookup to one driver.
//
// The lookup runs after the caller obtains its conversation slot.
//
//   - A queued request uses the login active when its turn starts.
func NewRunner[W Worker, S Session[W]](
	pool *Pool[W],
	timeout time.Duration,
	factory func(context.Context) (WorkerFactory[W], error),
) *Runner[W, S] {
	var runner Runner[W, S]
	runner.workers = pool
	runner.timeout = timeout
	runner.factory = factory

	return &runner
}

// Run applies one timeout to queueing, startup and prediction.
//
// Predict verifies the caller's history. Only the worker that created the
// conversation can use it for another prediction.
//
//   - Replacing a worker forces a fresh conversation.
//   - The pool can recycle the worker after the prediction returns.
func (r *Runner[W, S]) Run(
	ctx context.Context,
	req resolver.ResolvedRequest,
	writer provider.EventWriter,
	run func(context.Context, W, S, provider.EventWriter) (S, provider.Result, error),
) (provider.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	predict := func(
		ctx context.Context,
		prior S,
		output provider.EventWriter,
	) (S, provider.Result, error) {
		var empty S
		factory, err := r.factory(ctx)
		if err != nil {
			return empty, provider.Result{}, err
		}

		worker, release, err := r.workers.Acquire(
			ctx,
			factory.Identity,
			req.ConversationKey(),
			factory.Start,
		)
		if err != nil {
			slog.WarnContext(
				ctx,
				"clitransport.worker.failed",
				"provider",
				req.Provider.String(),
				"error_type",
				fmt.Sprintf("%T", err),
			)

			return empty, provider.Result{}, fmt.Errorf("acquire CLI worker: %w", err)
		}
		defer release()

		if prior != empty && prior.Worker() != worker {
			prior = empty
		}

		return run(ctx, worker, prior, output)
	}

	return Predict(ctx, &r.cache, req, writer, predict)
}

// Close releases idle conversations before stopping their workers.
//
// The cache rejects new predictions during shutdown.
//
//   - A worker shutdown failure returns an error.
func (r *Runner[W, S]) Close(ctx context.Context) error {
	r.cache.Close(ctx)

	if err := r.workers.Close(); err != nil {
		slog.WarnContext(ctx, "clitransport.worker.close_failed", "err", err)

		return fmt.Errorf("close CLI workers: %w", err)
	}

	return nil
}
