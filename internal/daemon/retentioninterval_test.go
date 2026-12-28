package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestRetentionRunsAtStartAndAtEachInterval(t *testing.T) {
	t.Parallel()

	synctest.Test(
		t,
		func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var passes atomic.Int64
			go repeatRetention(ctx, func() { passes.Add(1) })

			for _, step := range []struct {
				wait time.Duration
				want int64
			}{
				{wait: 0, want: 1},
				{wait: storageRetentionInterval - time.Second, want: 1},
				{wait: time.Second, want: 2},
				{wait: 2 * storageRetentionInterval, want: 4},
			} {
				time.Sleep(step.wait)
				synctest.Wait()

				if count := passes.Load(); count != step.want {
					t.Errorf("after %v more: %d passes, want %d", step.wait, count, step.want)
				}
			}
		},
	)
}
