package capture

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type steppedClock struct {
	mu       sync.Mutex
	current  time.Time
	upcoming []time.Time
}

func (c *steppedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.upcoming) > 0 {
		c.current = c.upcoming[0]
		c.upcoming = c.upcoming[1:]
	}

	return c.current
}

func (c *steppedClock) set(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.current = now
}

func (c *steppedClock) queue(times ...time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.upcoming = append(c.upcoming, times...)
}

func TestInsertRotatesToNewHourFile(t *testing.T) {
	firstTime := time.Date(2026, time.December, 6, 10, 59, 0, 0, time.UTC)
	secondTime := time.Date(2026, time.December, 6, 11, 0, 0, 0, time.UTC)
	clock := &steppedClock{mu: sync.Mutex{}, current: firstTime, upcoming: nil}
	directory := t.TempDir()
	store := openTestStore(
		t,
		Config{DBPath: filepath.Join(directory, "capture.db"), Dir: directory, Now: clock.Now},
	)
	clock.queue(firstTime, secondTime)

	for _, requestID := range []string{"first", "second"} {
		store.Record(Record{
			Timestamp:    time.Now(),
			RequestID:    requestID,
			RequestBody:  []byte("request " + requestID),
			ResponseBody: []byte("response " + requestID),
		})
	}

	if err := store.Close(context.Background(), "test"); err != nil {
		t.Fatalf("Close: %v", err)
	}

	files, err := listHourFiles(directory)
	if err != nil {
		t.Fatalf("listHourFiles: %v", err)
	}

	wantNames := []string{"capture-2026120610.db", "capture-2026120611.db"}
	wantRequestIDs := []string{"first", "second"}
	if len(files) != len(wantNames) {
		t.Fatalf("hour files = %+v, want %v", files, wantNames)
	}

	for index, file := range files {
		if filepath.Base(file.Path) != wantNames[index] {
			t.Fatalf("hour file %d = %s, want %s", index, file.Path, wantNames[index])
		}

		database := openVerifier(t, file.Path)
		var requestCount int
		var requestID string
		if err := database.QueryRow(`SELECT count(*), max(request_id) FROM requests`).Scan(
			&requestCount,
			&requestID,
		); err != nil {
			t.Fatalf("count requests in %s: %v", file.Path, err)
		}

		if requestCount != 1 || requestID != wantRequestIDs[index] {
			t.Fatalf(
				"%s requests = %d with id %q, want 1 with id %q",
				file.Path,
				requestCount,
				requestID,
				wantRequestIDs[index],
			)
		}

		var bodyCount int
		if err := database.QueryRow(
			`SELECT count(*) FROM bodies WHERE request_row_id IN (SELECT id FROM requests)`,
		).Scan(
			&bodyCount,
		); err != nil {
			t.Fatalf("count bodies in %s: %v", file.Path, err)
		}

		if bodyCount != 2 {
			t.Fatalf("%s bodies = %d, want 2", file.Path, bodyCount)
		}
	}
}

func TestReloadAfterRotationKeepsCurrentHourRows(t *testing.T) {
	clock := &steppedClock{
		mu:       sync.Mutex{},
		current:  time.Date(2026, time.December, 6, 10, 30, 0, 0, time.UTC),
		upcoming: nil,
	}
	directory := t.TempDir()
	cfg := Config{
		DBPath:              filepath.Join(directory, "capture.db"),
		Dir:                 directory,
		Now:                 clock.Now,
		InitializeRetention: true,
		RetentionResolved:   true,
		RetentionMaxAge:     7 * 24 * time.Hour,
		RetentionInterval:   time.Millisecond,
	}
	first := openTestStore(t, cfg)
	clock.set(time.Date(2026, time.December, 6, 11, 5, 0, 0, time.UTC))

	for _, requestID := range []string{"a", "b", "c"} {
		first.Record(Record{
			Timestamp:   time.Now(),
			RequestID:   requestID,
			RequestBody: []byte("x"),
		})
	}

	if err := first.Close(context.Background(), "test"); err != nil {
		t.Fatalf("Close first store: %v", err)
	}

	clock.set(time.Date(2026, time.December, 6, 11, 20, 0, 0, time.UTC))
	second := openTestStore(t, cfg)
	if second.CurrentSegmentPath() != first.CurrentSegmentPath() {
		t.Fatalf(
			"reopened hour file = %s, want %s",
			second.CurrentSegmentPath(),
			first.CurrentSegmentPath(),
		)
	}

	second.prune(context.Background())
	if err := second.Close(context.Background(), "test"); err != nil {
		t.Fatalf("Close second store: %v", err)
	}

	database := openVerifier(t, second.CurrentSegmentPath())
	var requestCount int
	if err := database.QueryRow(`SELECT count(*) FROM requests`).Scan(&requestCount); err != nil {
		t.Fatalf("count requests: %v", err)
	}

	if requestCount != 3 {
		t.Fatalf("requests after reload and retention = %d, want 3", requestCount)
	}
}
