package conversation

import (
	"strconv"
	"testing"
	"time"
)

func TestReorientSnapshotCacheDropsIdleAndOldEntries(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 27, 12, 0, 0, 0, time.UTC)
	cache := newReorientSnapshotCache(func() time.Time { return now })
	key := func(path int) reorientSnapshotKey {
		return reorientSnapshotKey{artifactPath: strconv.Itoa(path)}
	}
	requireFound := func(path int, want bool) {
		t.Helper()

		if _, found := cache.get(key(path)); found != want {
			t.Fatalf("snapshot %d found = %v, want %v", path, found, want)
		}
	}

	for path := range reorientSnapshotLimit {
		cache.put(key(path), reorientSnapshot{})
	}

	// Snapshot 0 has the most recent reader, and the next put drops 1.
	requireFound(0, true)
	cache.put(key(reorientSnapshotLimit), reorientSnapshot{})
	requireFound(0, true)
	requireFound(1, false)

	now = now.Add(reorientSnapshotIdle - time.Second)
	requireFound(0, true)

	now = now.Add(time.Second)
	requireFound(0, true)
	requireFound(reorientSnapshotLimit, false)

	if len(cache.entries) != 1 {
		t.Fatalf("entries = %d after the idle time, want 1", len(cache.entries))
	}
}
