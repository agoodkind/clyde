package daemon

import (
	"context"
	"time"

	"goodkind.io/clyde/internal/clock"
)

type ingestionClockKey struct{}

// WithIngestionClock sets the clock for transcript age and reported sync
// completion times. The clock does not control when workers run.
//
// A caller can advance the clock after replacing a fixture:
//
//	ctx := WithIngestionClock(parent, fixtureClock.Now)
func WithIngestionClock(ctx context.Context, now func() time.Time) context.Context {
	return context.WithValue(ctx, ingestionClockKey{}, now)
}

func ingestionClock(ctx context.Context) func() time.Time {
	if now, ok := ctx.Value(ingestionClockKey{}).(func() time.Time); ok {
		return now
	}

	return clock.Now
}
