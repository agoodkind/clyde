package quota_test

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"goodkind.io/clyde/internal/adapter/quota"
)

func TestQuotaReuseAndExpiry(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			var cache quota.Cache
			var reads atomic.Int32
			var calls sync.WaitGroup
			now := time.Unix(100, 0)
			reset := now.Add(10 * time.Second)
			release := make(chan struct{})
			read := func() {
				got, err := cache.Read(
					t.Context(),
					"account",
					func() time.Time { return now },
					func() (quota.UsageSnapshot, error) {
						reads.Add(1)
						<-release

						return quota.UsageSnapshot{
							Windows: []quota.UsageWindow{
								{Duration: 5 * time.Hour, UsedPercent: 25, ResetsAt: &reset},
							},
						}, nil
					},
				)
				if err != nil || len(got.Windows) != 1 || got.Windows[0].UsedPercent != 25 {
					t.Errorf("read = %+v, %v", got, err)
				}
			}
			calls.Go(read)
			calls.Go(read)
			synctest.Wait()
			close(release)
			calls.Wait()
			if reads.Load() != 1 {
				t.Fatalf("concurrent calls made %d upstream requests", reads.Load())
			}

			now = reset
			reset = now.Add(time.Hour)
			read()
			now = now.Add(59 * time.Second)
			read()
			if reads.Load() != 2 {
				t.Fatalf("expected one refresh after quota reset, got %d reads", reads.Load())
			}

			now = now.Add(time.Second)
			read()
			if reads.Load() != 3 {
				t.Fatalf("expected a refresh at one minute, got %d reads", reads.Load())
			}
		},
	)
}

func TestReadWithTTLRefreshesWhenActiveTTLIsShorterThanIdleEntry(t *testing.T) {
	var cache quota.Cache
	var reads atomic.Int32
	now := time.Unix(1_000, 0)
	reset := now.Add(5 * time.Hour)
	load := func() (quota.UsageSnapshot, error) {
		reads.Add(1)

		return quota.UsageSnapshot{
			Windows: []quota.UsageWindow{
				{Duration: quota.FiveHours, UsedPercent: 10, ResetsAt: &reset},
			},
		}, nil
	}

	if _, err := cache.ReadWithTTL(
		t.Context(),
		"acct",
		func() time.Time { return now },
		20*time.Minute,
		load,
	); err != nil {
		t.Fatal(err)
	}

	now = now.Add(5 * time.Minute)
	if _, err := cache.ReadWithTTL(
		t.Context(),
		"acct",
		func() time.Time { return now },
		20*time.Minute,
		load,
	); err != nil {
		t.Fatal(err)
	}

	if reads.Load() != 1 {
		t.Fatalf("idle read refreshed early: %d reads, want 1", reads.Load())
	}

	if _, err := cache.ReadWithTTL(
		t.Context(),
		"acct",
		func() time.Time { return now },
		2*time.Minute,
		load,
	); err != nil {
		t.Fatal(err)
	}

	if reads.Load() != 2 {
		t.Fatalf("active read did not refresh stale idle entry: %d reads, want 2", reads.Load())
	}
}
