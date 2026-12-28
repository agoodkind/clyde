package capture

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// settledFixture has a store with a controlled clock. A test adds a file that
// the store did not write to observe whether a pass lists the folder.
type settledFixture struct {
	store *Store
	now   time.Time
}

func newSettledFixture(t *testing.T, maxAge time.Duration, maxBytes int64) *settledFixture {
	t.Helper()

	fixture := &settledFixture{store: nil, now: testCaptureHour.Add(10 * time.Minute)}
	fixture.store = openTestStore(
		t,
		Config{
			Now:               func() time.Time { return fixture.now },
			RetentionResolved: true,
			RetentionMaxAge:   maxAge,
			RetentionMaxBytes: maxBytes,
			RetentionInterval: time.Hour,
		},
	)

	return fixture
}

func (fixture *settledFixture) addFile(t *testing.T, hoursAgo int, size int64) string {
	t.Helper()

	hour := testCaptureHour.Add(-time.Duration(hoursAgo) * time.Hour)
	path := SegmentPath(fixture.store.cfg.Dir, hour)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func (fixture *settledFixture) pass(t *testing.T, path string, wantFile bool) {
	t.Helper()

	if err := fixture.store.pruneHourFiles(t.Context()); err != nil {
		t.Fatal(err)
	}

	_, err := os.Stat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}

	if exists := err == nil; exists != wantFile {
		t.Fatalf("at %v the hour file exists = %t, want %t", fixture.now, exists, wantFile)
	}
}

func TestSettledPassListsAgainAfterCommit(t *testing.T) {
	const limit = 1_000_000

	fixture := newSettledFixture(t, 0, limit)
	kept := fixture.addFile(t, 1, 1)
	fixture.pass(t, kept, true)

	large := fixture.addFile(t, 2, limit)
	fixture.pass(t, large, true)

	if err := fixture.store.InsertShape(
		t.Context(),
		DriftShape{Timestamp: testCaptureHour, Upstream: "test", Fingerprint: "commit"},
	); err != nil {
		t.Fatal(err)
	}

	fixture.pass(t, large, false)
	fixture.pass(t, kept, true)
}

func TestSettledPassListsAgainInTheNextHour(t *testing.T) {
	const limit = 1_000_000

	fixture := newSettledFixture(t, 0, limit)
	kept := fixture.addFile(t, 1, 1)
	fixture.pass(t, kept, true)

	large := fixture.addFile(t, 2, limit)
	fixture.now = testCaptureHour.Add(time.Hour)
	fixture.pass(t, large, false)
}

// TestSettledPassKeepsAgeLimitOnTime uses an age limit that ends inside an
// hour, and the writer does not commit.
func TestSettledPassKeepsAgeLimitOnTime(t *testing.T) {
	fixture := newSettledFixture(t, 90*time.Minute, 0)
	path := fixture.addFile(t, 1, 1)
	fixture.pass(t, path, true)

	fixture.now = testCaptureHour.Add(90 * time.Minute)
	fixture.pass(t, path, true)

	fixture.now = fixture.now.Add(time.Nanosecond)
	fixture.pass(t, path, false)
}
