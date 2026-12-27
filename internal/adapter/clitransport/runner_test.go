package clitransport

import (
	"context"
	"testing"
	"time"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
)

type runnerSession struct {
	worker *testWorker
	closed bool
}

func (s *runnerSession) Worker() *testWorker   { return s.worker }
func (s *runnerSession) Close(context.Context) { s.closed = true }

func TestRunnerReplacesConversationWithItsWorker(t *testing.T) {
	t.Parallel()
	identity := "first"
	factory := func(context.Context) (WorkerFactory[*testWorker], error) {
		return WorkerFactory[*testWorker]{
			Identity: identity,
			Start: func(context.Context) (*testWorker, error) {
				return &testWorker{stopped: make(chan struct{})}, nil
			},
		}, nil
	}
	runner := NewRunner[*testWorker, *runnerSession](NewPool[*testWorker](1), time.Minute, factory)
	request := chatRequest("chat")
	var current *runnerSession
	predict := func(
		_ context.Context,
		worker *testWorker,
		previous *runnerSession,
		output provider.EventWriter,
	) (*runnerSession, provider.Result, error) {
		if previous != nil {
			t.Fatal("a new login reused a conversation from the previous worker")
		}

		current = &runnerSession{worker: worker}
		result := provider.Result{FinishReason: "stop"}

		return current, result, output.WriteEvent(render.TextDelta{Text: "previous answer"})
	}
	if _, err := runner.Run(t.Context(), request, nil, predict); err != nil {
		t.Fatal(err)
	}

	original := current
	identity = "second"
	nextTurn(&request)
	if _, err := runner.Run(t.Context(), request, nil, predict); err != nil {
		t.Fatal(err)
	}

	if original.worker == current.worker || original.worker.closes != 1 ||
		!original.closed || current.closed {
		t.Fatal("login change did not retire only the previous conversation and worker")
	}

	if err := runner.Close(t.Context()); err != nil {
		t.Fatal(err)
	}

	if !current.closed || current.worker.closes != 1 {
		t.Fatal("shutdown left an active conversation or worker")
	}
}
