package quota

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

type cachedUsage struct {
	ready    chan struct{}
	snapshot UsageSnapshot
	storedAt time.Time
	expires  time.Time
	err      error
}

// Cache shares a provider's concurrent quota reads by credential fingerprint.
type Cache struct {
	mu      sync.Mutex
	entries map[string]*cachedUsage
}

// Read reuses a result until the first reset or one minute elapses.
//
// Results:
//   - snapshot: a copy of the current windows for this login.
//   - error: cancellation, provider failure or invalid measurements.
func (c *Cache) Read(
	ctx context.Context,
	fingerprint string,
	now func() time.Time,
	load func() (UsageSnapshot, error),
) (UsageSnapshot, error) {
	return c.ReadWithTTL(ctx, fingerprint, now, time.Minute, load)
}

// ReadWithTTL reuses a cached quota result until ttl or the earliest window
// reset elapses.
//
// Results:
//   - snapshot: a copy of the current windows for this login.
//   - error: cancellation, provider failure or invalid measurements.
func (c *Cache) ReadWithTTL(
	ctx context.Context,
	fingerprint string,
	now func() time.Time,
	ttl time.Duration,
	load func() (UsageSnapshot, error),
) (UsageSnapshot, error) {
	if ttl <= 0 {
		ttl = time.Minute
	}

	entry, owner := c.reserve(fingerprint, now(), ttl)
	if owner {
		snapshot, err := load()
		c.publish(fingerprint, entry, snapshot, err, now(), ttl)
	}

	select {
	case <-ctx.Done():
		slog.WarnContext(ctx, "adapter.quota.wait_canceled", "err", ctx.Err())

		return UsageSnapshot{}, fmt.Errorf("wait for account usage: %w", ctx.Err())
	case <-entry.ready:
		windows := slices.Clone(entry.snapshot.Windows)
		for i, window := range windows {
			if window.ResetsAt != nil {
				reset := *window.ResetsAt
				windows[i].ResetsAt = &reset
			}
		}

		return UsageSnapshot{Windows: windows}, entry.err
	}
}

func (c *Cache) reserve(key string, now time.Time, ttl time.Duration) (*cachedUsage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil {
		c.entries = make(map[string]*cachedUsage)
	}

	for id, entry := range c.entries {
		if entryExpired(entry, now, ttl) {
			delete(c.entries, id)
		}
	}

	if hit := c.entries[key]; hit != nil {
		return hit, false
	}

	var entry cachedUsage
	entry.ready = make(chan struct{})
	c.entries[key] = &entry

	return &entry, true
}

func entryExpired(entry *cachedUsage, now time.Time, ttl time.Duration) bool {
	if !entry.expires.IsZero() && !entry.expires.After(now) {
		return true
	}

	if ttl > 0 && !entry.storedAt.IsZero() && !entry.storedAt.Add(ttl).After(now) {
		return true
	}

	return false
}

func (c *Cache) publish(
	key string,
	entry *cachedUsage,
	snapshot UsageSnapshot,
	err error,
	now time.Time,
	ttl time.Duration,
) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer close(entry.ready)

	if err == nil && !snapshot.Valid(now) {
		err = ErrInvalidUsage
	}

	if err != nil {
		entry.err = err
		delete(c.entries, key)

		return
	}

	entry.snapshot = snapshot
	entry.storedAt = now
	entry.expires = now.Add(ttl)

	for _, window := range snapshot.Windows {
		if window.ResetsAt != nil && window.ResetsAt.Before(entry.expires) {
			entry.expires = *window.ResetsAt
		}
	}
}
