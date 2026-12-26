package clitransport

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func startTestWorker(context.Context) (*testWorker, error) {
	return &testWorker{stopped: make(chan struct{})}, nil
}

func TestAcquireKeepsConversationOnOneWorker(t *testing.T) {
	t.Parallel()

	pool := NewPool[*testWorker](3)
	get := func(key string) *testWorker {
		t.Helper()

		worker, release, err := pool.Acquire(t.Context(), "account", key, startTestWorker)
		if err != nil {
			t.Fatal(err)
		}

		release()

		return worker
	}
	original := get("conversation")

	for range 4 {
		get("")
		if get("conversation") != original {
			t.Fatal("an anonymous request changed conversation affinity")
		}
	}

	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestAcquireWaitsForAllUsersBeforeLoginReplacement(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			pool := NewPool[*testWorker](1)
			old, release, err := pool.Acquire(t.Context(), "first", "one", startTestWorker)
			if err != nil {
				t.Fatal(err)
			}

			second, releaseSecond, err := pool.Acquire(t.Context(), "first", "two", startTestWorker)
			if err != nil || second != old {
				t.Fatalf("same login could not share the worker: %v", err)
			}

			type acquisition struct {
				worker *testWorker
				err    error
			}
			replace := func(ctx context.Context) <-chan acquisition {
				done := make(chan acquisition, 1)
				go func() {
					worker, finish, acquireErr := pool.Acquire(
						ctx,
						"next",
						"three",
						startTestWorker,
					)
					if acquireErr == nil {
						finish()
					}

					done <- acquisition{worker: worker, err: acquireErr}
				}()
				synctest.Wait()

				return done
			}

			ctx, cancel := context.WithCancel(t.Context())
			waiting := replace(ctx)
			cancel()
			if result := <-waiting; !errors.Is(
				result.err,
				context.Canceled,
			) || result.worker != nil {
				t.Fatalf("canceled login received a worker: %+v", result)
			}

			replacement := replace(t.Context())
			release()
			synctest.Wait()

			if old.closes != 0 || len(replacement) != 0 {
				t.Error("login changed while another request still used the original worker")
			}

			releaseSecond()
			result := <-replacement
			if result.err != nil || result.worker == nil || result.worker == old ||
				old.closes != 1 {
				t.Fatalf("replacement failed: %+v, previous worker closes = %d", result, old.closes)
			}

			if err := pool.Close(); err != nil {
				t.Fatal(err)
			}
		},
	)
}
