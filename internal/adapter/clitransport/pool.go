package clitransport

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"log/slog"
	"math"
	"sync"
	"time"
)

const cleanupTimeout = 2 * time.Second

var errPoolClosed = errors.New("worker pool closed")

// Worker owns one CLI connection and its child process.
type Worker interface {
	comparable
	Done() <-chan struct{}
	Close() error
}

// Pool reuses workers across independent predictions.
type Pool[T Worker] struct {
	mu      sync.Mutex
	limit   int
	next    int
	seed    maphash.Seed
	slots   []workerSlot[T]
	closed  bool
	stopped chan struct{}
	recycle func(T) bool
}

type workerSlot[T Worker] struct {
	worker   T
	ready    bool
	identity string
	starting chan struct{}
	users    int
	idle     chan struct{}
}

// NewPool limits the number of CLI processes for one driver.
//
// Each process can serve concurrent requests.
//
// Example limit:
//
//	2
func NewPool[T Worker](limit int) *Pool[T] {
	var pool Pool[T]
	pool.limit = max(1, limit)
	pool.seed = maphash.MakeSeed()
	pool.stopped = make(chan struct{})

	return &pool
}

// RecycleWhen sets a retirement policy before the first acquisition.
//
// The pool waits for active predictions before replacing a worker.
//
// Results:
//   - pool: the original pool with the retirement policy installed.
func (p *Pool[T]) RecycleWhen(retire func(T) bool) *Pool[T] {
	p.recycle = retire

	return p
}

// Acquire pins a conversation to a worker until release. Requests without
// an identity use round robin. A login change waits for outstanding users.
//
// Results:
//   - worker: a live process for the selected login.
//   - release: call once after the prediction completes.
//   - error: startup, cancellation or shutdown failure.
func (p *Pool[T]) Acquire(
	ctx context.Context,
	identity string,
	key string,
	start func(context.Context) (T, error),
) (T, func(), error) {
	var zero T
	p.mu.Lock()
	index := p.next
	if key != "" {
		index = int(maphash.String(p.seed, key)&math.MaxInt) % p.limit
	} else {
		p.next = (index + 1) % p.limit
	}

	for !p.closed {
		for index >= len(p.slots) {
			var empty workerSlot[T]
			p.slots = append(p.slots, empty)
		}

		slot := &p.slots[index]
		wait := slot.starting
		if wait == nil {
			if slot.reusable(identity) && (p.recycle == nil || !p.recycle(slot.worker)) {
				if slot.users == 0 {
					slot.idle = make(chan struct{})
				}

				slot.users++
				worker := slot.worker
				p.mu.Unlock()

				return worker, func() { p.release(index) }, nil
			}

			if slot.users == 0 {
				wait = make(chan struct{})
				old := *slot
				slot.starting = wait
				slot.ready = false
				p.mu.Unlock()

				return p.replace(ctx, index, old, identity, start, wait)
			}

			wait = slot.idle
		}

		p.mu.Unlock()
		select {
		case <-ctx.Done():
			slog.WarnContext(ctx, "clitransport.worker.wait_cancelled", "err", ctx.Err())

			return zero, nil, fmt.Errorf("wait for CLI worker: %w", ctx.Err())
		case <-p.stopped:
			return zero, nil, errPoolClosed
		case <-wait:
			p.mu.Lock()
		}
	}

	p.mu.Unlock()

	return zero, nil, errPoolClosed
}

func (p *Pool[T]) release(index int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		slot := &p.slots[index]
		slot.users--
		if slot.users == 0 {
			close(slot.idle)
		}
	}
}

func (slot workerSlot[T]) reusable(identity string) bool {
	if !slot.ready || slot.identity != identity {
		return false
	}

	select {
	case <-slot.worker.Done():
		return false
	default:
		return true
	}
}

// Close stops all workers and prevents new requests from starting one.
//
// A startup that finishes after shutdown closes its own worker.
//
// Results:
//   - error: failures from worker shutdown.
func (p *Pool[T]) Close() error {
	p.mu.Lock()
	if !p.closed {
		close(p.stopped)
	}

	p.closed = true
	slots := p.slots
	p.slots = nil
	p.mu.Unlock()
	var failure error

	for _, slot := range slots {
		if slot.ready {
			failure = errors.Join(failure, slot.worker.Close())
		}
	}

	return failure
}

func (p *Pool[T]) replace(
	ctx context.Context,
	index int,
	old workerSlot[T],
	identity string,
	start func(context.Context) (T, error),
	wait chan struct{},
) (T, func(), error) {
	var worker T
	var err error
	if old.ready {
		err = old.worker.Close()
	}

	if err == nil {
		worker, err = start(ctx)
	}

	p.mu.Lock()
	closed := p.closed
	if !closed {
		p.slots[index] = workerSlot[T]{
			worker:   worker,
			identity: identity,
			ready:    err == nil,
			starting: nil,
			users:    0,
			idle:     nil,
		}
		if err == nil {
			p.slots[index].users = 1
			p.slots[index].idle = make(chan struct{})
		}
	}

	close(wait)
	p.mu.Unlock()
	if closed && err == nil {
		err = errors.Join(errPoolClosed, worker.Close())
	}

	if err != nil {
		var zero T

		return zero, nil, err
	}

	return worker, func() { p.release(index) }, nil
}

// CleanupContext bounds CLI cleanup even after a client disconnects.
//
// Each provider cancels its own protocol operations within the same budget.
//
// Results:
//   - ctx: a cleanup deadline with the original request metadata.
//   - cancel: releases the timer after cleanup.
func CleanupContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), cleanupTimeout)
}
