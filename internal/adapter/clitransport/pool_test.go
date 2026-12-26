package clitransport

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

type testWorker struct {
	stopped chan struct{}
	closes  int
}

func (w *testWorker) Done() <-chan struct{} { return w.stopped }
func (w *testWorker) Close() error {
	w.closes++

	return nil
}

func TestPoolReplacesStoppedWorkersAndChangedLogins(t *testing.T) {
	t.Parallel()
	pool := NewPool[*testWorker](2)
	start := func(context.Context) (*testWorker, error) {
		return &testWorker{stopped: make(chan struct{})}, nil
	}
	get := func(identity string) *testWorker {
		t.Helper()
		worker, release, err := pool.Acquire(t.Context(), identity, "", start)
		if err != nil {
			t.Fatal(err)
		}

		release()

		return worker
	}
	first, second := get("account"), get("account")
	if first == second || get("account") != first {
		t.Fatal("expected two workers in rotation")
	}

	close(second.stopped)
	third := get("account")
	if third == second || second.closes != 1 {
		t.Fatal("did not close the worker after its reader stopped")
	}

	fourth := get("other")
	if fourth == first || first.closes != 1 {
		t.Fatal("reused a different login")
	}

	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}

	if third.closes != 1 || fourth.closes != 1 {
		t.Fatal("shutdown left workers running")
	}
}

func TestPoolShutdownDuringStartup(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			pool := NewPool[*testWorker](1)
			started := make(chan bool)
			worker := &testWorker{stopped: make(chan struct{})}
			start := func(context.Context) (*testWorker, error) {
				<-started

				return worker, nil
			}
			get := func() <-chan error {
				done := make(chan error, 1)
				go func() { _, _, err := pool.Acquire(t.Context(), "", "", start); done <- err }()
				synctest.Wait()

				return done
			}
			pending := get()
			waiting := get()
			if err := pool.Close(); err != nil {
				t.Fatal(err)
			}

			if !errors.Is(<-waiting, errPoolClosed) {
				t.Error("shutdown did not stop the waiting request")
			}

			close(started)
			if !errors.Is(<-pending, errPoolClosed) || worker.closes != 1 {
				t.Fatal("late worker survived shutdown")
			}
		},
	)
}
