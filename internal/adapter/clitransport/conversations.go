package clitransport

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
)

const maxIdleConversations = 128

// Conversation represents a temporary context on one live worker.
type Conversation interface {
	comparable
	Close(ctx context.Context)
}

// Conversations serializes predictions per chat and caches completed
// contexts. Each driver owns one cache. Its zero value is ready for use.
type Conversations[T Conversation] struct {
	mu      sync.Mutex
	entries map[string]*conversationEntry[T]
	clock   uint64
	idle    int
	closed  bool
}

type conversationEntry[T Conversation] struct {
	session T
	history historyStamp
	ready   chan struct{}
	used    uint64
}

// Predict gives run a prior context only for an exact continuation. The
// driver checks that the original worker still owns it before using it.
//
// Results:
//   - result: the provider prediction for this request.
//   - error: waiting or generation failed.
func Predict[T Conversation](
	ctx context.Context,
	cache *Conversations[T],
	req resolver.ResolvedRequest,
	writer provider.EventWriter,
	run func(context.Context, T, provider.EventWriter) (T, provider.Result, error),
) (provider.Result, error) {
	key := req.ConversationKey()
	entry, err := cache.acquire(ctx, key)
	if err != nil {
		return provider.Result{}, err
	}

	var empty T
	prior := entry.session
	entry.session = empty
	defer cache.release(ctx, key, entry)
	if prior != empty && !entry.history.matches(req) {
		prior.Close(ctx)
		prior = empty
	}

	output := newPredictionWriter(writer)
	session, result, err := run(ctx, prior, output)
	if prior != empty && prior != session {
		prior.Close(ctx)
	}

	if session != empty {
		if key != "" && err == nil && ctx.Err() == nil && result.FinishReason == "stop" &&
			result.ToolCallCount == 0 && output.reusable() {
			entry.history = stampHistory(req, output)
			if entry.history.valid {
				entry.session = session

				return result, nil
			}
		}

		session.Close(ctx)
	}

	return result, err
}

func (c *Conversations[T]) acquire(ctx context.Context, key string) (*conversationEntry[T], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*conversationEntry[T])
	}

	for !c.closed {
		if err := ctx.Err(); err != nil {
			slog.WarnContext(ctx, "clitransport.conversation.wait_cancelled", "err", err)

			return nil, fmt.Errorf("wait for CLI conversation: %w", err)
		}

		entry := c.entries[key]
		if entry == nil {
			entry = new(conversationEntry[T])
			entry.ready = make(chan struct{})
			if key != "" {
				c.entries[key] = entry
			}

			return entry, nil
		}

		if entry.ready == nil {
			entry.ready = make(chan struct{})
			c.idle--

			return entry, nil
		}

		ready := entry.ready
		c.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-ready:
		}

		c.mu.Lock()
	}

	return nil, errPoolClosed
}

func (c *Conversations[T]) release(ctx context.Context, key string, entry *conversationEntry[T]) {
	c.mu.Lock()
	close(entry.ready)
	entry.ready = nil
	var empty T
	if c.closed || entry.session == empty {
		delete(c.entries, key)
		c.mu.Unlock()
		if entry.session != empty {
			entry.session.Close(ctx)
		}

		return
	}

	c.clock++
	entry.used = c.clock
	c.idle++
	if c.idle <= maxIdleConversations {
		c.mu.Unlock()

		return
	}

	// Only idle entries participate in eviction. A scan costs at most 129 idle comparisons.
	oldest := key

	for id, item := range c.entries {
		if item.ready == nil && item.used < c.entries[oldest].used {
			oldest = id
		}
	}

	victim := c.entries[oldest].session
	delete(c.entries, oldest)
	c.idle--
	c.mu.Unlock()
	victim.Close(ctx)
	slog.DebugContext(ctx, "clitransport.conversation.evicted")
}

// Close retires idle contexts. Active callers retire theirs on return.
//
// The driver closes worker processes after this call.
//
//   - An idle context releases its provider resources immediately.
//   - An active context cannot return to the cache.
func (c *Conversations[T]) Close(ctx context.Context) {
	c.mu.Lock()
	c.closed = true

	idle := make([]T, 0, c.idle)
	for key, item := range c.entries {
		if item.ready == nil {
			idle = append(idle, item.session)
			delete(c.entries, key)
		}
	}

	c.idle = 0
	c.mu.Unlock()

	for _, session := range idle {
		session.Close(ctx)
	}
}
