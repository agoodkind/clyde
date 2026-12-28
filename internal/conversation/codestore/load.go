package codestore

import (
	"context"
	"sync"
)

// collectionLoads has a channel for each collection that a request loads now.
// It has its own mutex because a request that creates a collection keeps the
// store mutex during its file writes.
type collectionLoads struct {
	mutex  sync.Mutex
	active map[string]chan struct{}
}

func newCollectionLoads() *collectionLoads {
	return &collectionLoads{mutex: sync.Mutex{}, active: make(map[string]chan struct{})}
}

// claim reports whether the caller owns the load. The owner must call finish.
// For another request, claim returns the channel that finish closes.
func (loads *collectionLoads) claim(name string) (<-chan struct{}, bool) {
	loads.mutex.Lock()
	defer loads.mutex.Unlock()

	if load, found := loads.active[name]; found {
		return load, false
	}

	loads.active[name] = make(chan struct{})

	return nil, true
}

func (loads *collectionLoads) finish(name string) {
	loads.mutex.Lock()
	defer loads.mutex.Unlock()

	close(loads.active[name])
	delete(loads.active, name)
}

func (store *Store) cachedCollection(name string) (*codeCollection, error) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	if store.closed {
		return nil, ErrStoreClosed
	}

	return store.collections[name], nil
}

// openedCollection returns a cached collection or loads it. While another
// request loads the collection, it waits for that request and then checks the
// cache again. If the other load failed, this request loads the collection.
func (store *Store) openedCollection(ctx context.Context, name string) (*codeCollection, error) {
	for {
		cached, err := store.cachedCollection(name)
		if err != nil || cached != nil {
			return cached, err
		}

		load, claimed := store.loads.claim(name)
		if claimed {
			return store.loadClaimed(ctx, name)
		}

		select {
		case <-ctx.Done():
			return nil, failed("wait for the load of collection "+name, ctx.Err())
		case <-load:
		}
	}
}

// loadClaimed opens the collection without the store mutex. Then it takes the
// mutex and checks the store again. If Close ran during the load, it closes the
// new handle and returns ErrStoreClosed.
func (store *Store) loadClaimed(ctx context.Context, name string) (*codeCollection, error) {
	defer store.loads.finish(name)

	// Another load can finish after the first cache check and before the claim.
	cached, err := store.cachedCollection(name)
	if err != nil || cached != nil {
		return cached, err
	}

	dir, err := store.directory(name)
	if err != nil {
		return nil, err
	}

	opened, err := store.open(ctx, dir)
	if err != nil {
		return nil, err
	}

	store.mutex.Lock()
	defer store.mutex.Unlock()
	if store.closed {
		opened.closeFiles()

		return nil, ErrStoreClosed
	}

	store.collections[name] = opened

	return opened, nil
}
