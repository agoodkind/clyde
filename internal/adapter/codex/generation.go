package codex

import (
	"context"
	"encoding/json"
	"fmt"

	"goodkind.io/clyde/internal/adapter/clitransport"
	"goodkind.io/clyde/internal/adapter/provider"
)

// A thread outlives its request only after Codex confirms turn completion.
type cliThread struct {
	worker *cliWorker
	id     string
}

type cliTurn struct {
	thread *cliThread
	id     string
	events *clitransport.Subscription
}

// Worker identifies the app-server process for this thread.
//
// Only that process can accept another turn on the same thread.
//
//   - A replacement process starts a new thread.
func (thread *cliThread) Worker() *cliWorker { return thread.worker }

// Close releases the app-server subscription for an ephemeral thread.
//
// Each prediction closes its own event queue independently.
//
//   - Evicting an idle thread sends thread/unsubscribe.
func (thread *cliThread) Close(parent context.Context) {
	select {
	case <-thread.worker.Done():
		return
	default:
	}

	ctx, cancel := clitransport.CleanupContext(parent)
	defer cancel()

	err := cliCall(
		ctx,
		thread.worker.rpc,
		"thread/unsubscribe",
		threadUnsubscribeParams{ThreadID: thread.id},
		nil,
	)
	if err != nil {
		thread.worker.owner.backend.log.WarnContext(
			ctx,
			"adapter.codex.cli.unsubscribe_failed",
			"err",
			err,
		)
	}
}

func (thread *cliThread) predict(ctx context.Context, input cliInput, writer provider.EventWriter) (
	provider.Result,
	error,
) {
	events, err := thread.worker.rpc.Subscribe(thread.id)
	if err != nil {
		thread.worker.owner.backend.log.WarnContext(
			ctx,
			"adapter.codex.cli.subscribe_failed",
			"err",
			err,
		)

		return provider.Result{}, fmt.Errorf("subscribe to Codex thread: %w", err)
	}
	defer events.Close()

	input.turn.ThreadID = thread.id
	var response cliTurnResponse
	if err := cliCall(ctx, thread.worker.rpc, "turn/start", input.turn, &response); err != nil {
		return provider.Result{}, err
	}

	if response.Turn.ID == "" {
		return provider.Result{}, errCLITurnLost
	}

	turn := cliTurn{thread: thread, id: response.Turn.ID, events: events}
	defer turn.finish(ctx)

	stream := newCLIStream(ctx, writer, thread.worker.owner.backend.cfg)
	stream.input.tools = input.tools
	stream.input.serial = input.serial

	return turn.await(ctx, stream, writer)
}

func (t *cliTurn) finish(parent context.Context) {
	if t.id == "" {
		return
	}

	ctx, cancel := clitransport.CleanupContext(parent)
	defer cancel()
	err := cliCall(
		ctx,
		t.thread.worker.rpc,
		"turn/interrupt",
		cliInterrupt{ThreadID: t.thread.id, TurnID: t.id},
		nil,
	)
	if err != nil {
		t.thread.worker.owner.backend.log.WarnContext(
			ctx,
			"adapter.codex.cli.interrupt_failed",
			"err",
			err,
		)
	}
}

// A late notification can identify the previous turn on this thread.
// Codex nests the ID in turn lifecycle events and uses turnId elsewhere.
func (t *cliTurn) matches(message clitransport.RPCEnvelope) bool {
	var identity struct {
		TurnID string    `json:"turnId"`
		Turn   RPCThread `json:"turn"`
	}
	if json.Unmarshal(message.Params, &identity) != nil {
		return false
	}

	return (identity.TurnID == "" || identity.TurnID == t.id) &&
		(identity.Turn.ID == "" || identity.Turn.ID == t.id)
}

func (t *cliTurn) await(ctx context.Context, stream *cliStream, writer provider.EventWriter) (
	provider.Result,
	error,
) {
	started := false
	predicted := false
	worker := t.thread.worker

	for {
		select {
		case <-ctx.Done():
			worker.owner.backend.log.WarnContext(
				ctx,
				"adapter.codex.cli.cancelled",
				"err",
				ctx.Err(),
			)

			return provider.Result{}, fmt.Errorf("wait for Codex prediction: %w", ctx.Err())
		case msg, ok := <-t.events.Events():
			if !ok {
				if failure := t.events.Err(); failure != nil {
					worker.owner.backend.log.WarnContext(
						ctx,
						"adapter.codex.cli.subscription_failed",
						"err",
						failure,
					)

					return provider.Result{}, fmt.Errorf("read Codex prediction: %w", failure)
				}

				return provider.Result{}, errCLITurnLost
			}

			worker.process.Touch()
			method := cliEventMethod(msg.Method)
			if method == cliThreadClosed {
				return provider.Result{}, errCLITurnLost
			}

			if !t.matches(msg) {
				continue
			}

			if !started && method != cliTurnDone {
				started = msg.Method == "turn/started"

				continue
			}

			// Wait for completion before reusing a thread. Only the first model
			// response contributes output, even if the worker emits more events.
			if predicted && method != cliTurnDone {
				continue
			}

			done, err := stream.consume(msg)
			if method == cliTurnDone {
				t.id = ""
			}

			if err != nil {
				return provider.Result{}, err
			}

			if !done {
				continue
			}

			if method == cliResponseDone && stream.result.ToolCallCount == 0 {
				predicted = true

				continue
			}

			return stream.complete(writer)
		}
	}
}
