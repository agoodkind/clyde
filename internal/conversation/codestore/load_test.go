package codestore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"

	"goodkind.io/lm-semantic-search/collection"
)

const loadedCollection = "loaded"

type loadResult struct {
	stored *codeCollection
	err    error
}

// pausedLoads replaces the open function of a store. Each load blocks until it
// receives one value from release or its context ends.
type pausedLoads struct {
	release chan error
	count   int
}

func (loads *pausedLoads) open(ctx context.Context, dir string) (*codeCollection, error) {
	loads.count++

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-loads.release:
		if err != nil {
			return nil, err
		}
	}

	stored := new(codeCollection)
	stored.dir = dir

	return stored, nil
}

func pausedStore(t *testing.T) (*Store, *pausedLoads) {
	t.Helper()

	store, err := Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}

	loads := &pausedLoads{release: make(chan error), count: 0}
	store.open = loads.open

	return store, loads
}

// startRequest returns after the request blocks.
func startRequest(ctx context.Context, store *Store) <-chan loadResult {
	finished := make(chan loadResult, 1)

	go func() {
		stored, err := store.openedCollection(ctx, loadedCollection)
		finished <- loadResult{stored: stored, err: err}
	}()
	synctest.Wait()

	return finished
}

func TestFirstRequestsShareOneLoad(t *testing.T) {
	t.Parallel()
	synctest.Test(
		t,
		func(t *testing.T) {
			store, loads := pausedStore(t)
			first := startRequest(t.Context(), store)
			others := make([]<-chan loadResult, 0)

			for range 7 {
				others = append(others, startRequest(t.Context(), store))
			}

			loads.release <- nil

			loaded := <-first
			if loaded.err != nil || loaded.stored == nil {
				t.Fatalf("the first request returned %v", loaded.err)
			}

			for _, finished := range others {
				if got := <-finished; got.err != nil || got.stored != loaded.stored {
					t.Errorf("a request returned another collection and error %v", got.err)
				}
			}

			if loads.count != 1 {
				t.Errorf("the requests started %d loads, want 1", loads.count)
			}
		},
	)
}

func TestSecondRequestLoadsAfterAFailedLoad(t *testing.T) {
	t.Parallel()
	synctest.Test(
		t,
		func(t *testing.T) {
			store, loads := pausedStore(t)
			ctx, cancel := context.WithCancel(t.Context())
			first := startRequest(ctx, store)
			second := startRequest(t.Context(), store)

			cancel()

			if got := <-first; !errors.Is(got.err, context.Canceled) {
				t.Errorf("the canceled load returned %v", got.err)
			}

			loads.release <- nil

			if got := <-second; got.err != nil || got.stored == nil || loads.count != 2 {
				t.Errorf("the second request returned %v after %d loads", got.err, loads.count)
			}
		},
	)
}

func TestRequestsReturnTheMissingCollectionError(t *testing.T) {
	t.Parallel()
	synctest.Test(
		t,
		func(t *testing.T) {
			store, loads := pausedStore(t)
			requests := []<-chan loadResult{
				startRequest(t.Context(), store),
				startRequest(t.Context(), store),
			}
			missing := fmt.Errorf("open: %w", collection.ErrCollectionMissing)

			for range requests {
				loads.release <- missing
			}

			for _, finished := range requests {
				if got := <-finished; !errors.Is(got.err, collection.ErrCollectionMissing) {
					t.Errorf("a request returned %v", got.err)
				}
			}
		},
	)
}

func TestSecondRequestEndsWithItsContext(t *testing.T) {
	t.Parallel()
	synctest.Test(
		t,
		func(t *testing.T) {
			store, loads := pausedStore(t)
			first := startRequest(t.Context(), store)
			ctx, cancel := context.WithCancel(t.Context())
			second := startRequest(ctx, store)

			cancel()

			if got := <-second; !errors.Is(got.err, context.Canceled) {
				t.Errorf("the canceled request returned %v", got.err)
			}

			loads.release <- nil

			if got := <-first; got.err != nil || loads.count != 1 {
				t.Errorf("the load returned %v after %d loads", got.err, loads.count)
			}
		},
	)
}

func TestCloseEndsRequestsDuringALoad(t *testing.T) {
	t.Parallel()
	synctest.Test(
		t,
		func(t *testing.T) {
			store, loads := pausedStore(t)
			requests := []<-chan loadResult{
				startRequest(t.Context(), store),
				startRequest(t.Context(), store),
			}

			store.Close()

			loads.release <- nil

			for _, finished := range requests {
				if got := <-finished; !errors.Is(got.err, ErrStoreClosed) {
					t.Errorf("a request returned %v after Close", got.err)
				}
			}

			if loads.count != 1 {
				t.Errorf("the requests started %d loads, want 1", loads.count)
			}
		},
	)
}
