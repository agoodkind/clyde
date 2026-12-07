package capture_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"goodkind.io/clyde/internal/mitm/capture"
)

type retentionTestStore struct {
	*capture.Store
	statePath string
}

type retentionClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *retentionClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *retentionClock) advance(duration time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(duration)
}

type retentionLog struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (l *retentionLog) Write(contents []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buffer.Write(contents)
}

func (l *retentionLog) count(event string) int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return strings.Count(l.buffer.String(), `"msg":"`+event+`"`)
}

var testCaptureHour = time.Date(2026, time.December, 6, 10, 0, 0, 0, time.UTC)

func testCaptureNow() time.Time {
	return testCaptureHour
}

func openRetentionStore(t *testing.T, cfg capture.Config) *retentionTestStore {
	t.Helper()

	return openRetentionStoreWithLog(t, cfg, nil)
}

func openRetentionStoreWithLog(
	t *testing.T,
	cfg capture.Config,
	logger *slog.Logger,
) *retentionTestStore {
	t.Helper()
	if cfg.DBPath == "" {
		cfg.DBPath = filepath.Join(t.TempDir(), "capture.db")
	}

	if cfg.Dir == "" {
		cfg.Dir = filepath.Dir(cfg.DBPath)
	}

	if cfg.Now == nil {
		cfg.Now = testCaptureNow
	}

	store, err := capture.Open(context.Background(), cfg, logger)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.StartWriter(context.Background()); err != nil {
		t.Fatalf("start capture writer: %v", err)
	}

	t.Cleanup(func() { _ = store.Close(context.Background(), "test cleanup") })

	return &retentionTestStore{Store: store, statePath: capture.StatePath(cfg.Dir)}
}

func writeHourFile(t *testing.T, dir string, hour time.Time, size int64) string {
	t.Helper()
	directory := filepath.Join(dir, "capture")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(directory, "capture-"+hour.UTC().Format("2006010215")+".db")

	for _, suffix := range []string{"", "-wal", "-shm"} {
		file, err := os.Create(path + suffix)
		if err != nil {
			t.Fatal(err)
		}

		if suffix == "" {
			if err := file.Truncate(size); err != nil {
				t.Fatal(err)
			}
		}

		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}

	return path
}

func requireHourFile(t *testing.T, path string, wantExists bool) {
	t.Helper()

	for _, suffix := range []string{"", "-wal", "-shm"} {
		_, err := os.Stat(path + suffix)
		exists := err == nil
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}

		if exists != wantExists {
			t.Fatalf("%s exists = %t, want %t", path+suffix, exists, wantExists)
		}
	}
}

func requireFileExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
}

func openRetentionVerifier(t *testing.T, path string) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite3", "file:"+path+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = database.Close() })

	return database
}

func runTestRetention(t *testing.T, store *retentionTestStore) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); store.RunRetention(ctx) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)

	return stop
}

func waitStateRetention(t *testing.T, store *retentionTestStore, query string, want int) {
	t.Helper()
	waitRetentionCount(t, store.statePath, query, want)
}

func waitRetentionCount(t *testing.T, path string, query string, want int) {
	t.Helper()
	database := openRetentionVerifier(t, path)
	deadline := time.Now().Add(10 * time.Second)

	for {
		var count int
		if err := database.QueryRow(query).Scan(&count); err != nil {
			t.Fatal(err)
		}

		if count == want {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("retention count = %d, want %d for %s", count, want, query)
		}

		time.Sleep(5 * time.Millisecond)
	}
}

func TestRetentionDeletesOldestHourFilesOverByteLimit(t *testing.T) {
	const (
		upstream      = "claude-code"
		hourFileBytes = int64(4_000_000)
	)
	directory := t.TempDir()
	oldest := writeHourFile(t, directory, testCaptureHour.Add(-2*time.Hour), hourFileBytes)
	newer := writeHourFile(t, directory, testCaptureHour.Add(-time.Hour), hourFileBytes)
	store := openRetentionStore(
		t,
		capture.Config{
			DBPath:            filepath.Join(directory, "capture.db"),
			Dir:               directory,
			RetentionResolved: true,
			RetentionMaxBytes: 6_000_000,
			RetentionInterval: time.Hour,
		},
	)
	if err := store.InsertShape(
		t.Context(),
		capture.DriftShape{Timestamp: testCaptureHour, Upstream: upstream, Fingerprint: "fresh"},
	); err != nil {
		t.Fatal(err)
	}

	if err := store.PruneHourFiles(t.Context()); err != nil {
		t.Fatal(err)
	}

	requireHourFile(t, oldest, false)
	requireHourFile(t, newer, true)
	requireFileExists(t, store.CurrentSegmentPath())
	shapes, err := store.ShapesForUpstream(t.Context(), upstream)
	if err != nil {
		t.Fatal(err)
	}

	if len(shapes) != 1 || shapes[0].Fingerprint != "fresh" {
		t.Fatalf("retained shapes = %+v, want only the fresh shape", shapes)
	}
}

func TestRetentionDeletesHourFilesPastMaxAge(t *testing.T) {
	directory := t.TempDir()
	expired := writeHourFile(t, directory, testCaptureHour.Add(-3*time.Hour), 1)
	retained := writeHourFile(t, directory, testCaptureHour.Add(-2*time.Hour), 1)
	store := openRetentionStore(
		t,
		capture.Config{
			DBPath:            filepath.Join(directory, "capture.db"),
			Dir:               directory,
			Now:               func() time.Time { return testCaptureHour.Add(30 * time.Minute) },
			RetentionResolved: true,
			RetentionMaxAge:   2 * time.Hour,
			RetentionInterval: time.Hour,
		},
	)

	if err := store.PruneHourFiles(t.Context()); err != nil {
		t.Fatal(err)
	}

	requireHourFile(t, expired, false)
	requireHourFile(t, retained, true)
	requireFileExists(t, store.CurrentSegmentPath())
}

func TestRetentionKeepsCurrentHourFile(t *testing.T) {
	const overLimitEvent = "mitm.capture.retention_current_file_over_limit"
	directory := t.TempDir()
	older := writeHourFile(t, directory, testCaptureHour.Add(-time.Hour), 1)
	retentionClock := &retentionClock{mu: sync.Mutex{}, now: testCaptureHour}
	logOutput := &retentionLog{mu: sync.Mutex{}, buffer: bytes.Buffer{}}
	store := openRetentionStoreWithLog(
		t,
		capture.Config{
			DBPath:            filepath.Join(directory, "capture.db"),
			Dir:               directory,
			Now:               retentionClock.Now,
			RetentionResolved: true,
			RetentionMaxBytes: 1,
			RetentionInterval: time.Hour,
		},
		slog.New(slog.NewJSONHandler(logOutput, nil)),
	)

	for range 2 {
		if err := store.PruneHourFiles(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	requireHourFile(t, older, false)
	requireFileExists(t, store.CurrentSegmentPath())
	if count := logOutput.count(overLimitEvent); count != 1 {
		t.Fatalf("%s logged %d times within one hour, want 1", overLimitEvent, count)
	}

	retentionClock.advance(time.Hour)
	if err := store.PruneHourFiles(t.Context()); err != nil {
		t.Fatal(err)
	}

	requireFileExists(t, store.CurrentSegmentPath())
	if count := logOutput.count(overLimitEvent); count != 2 {
		t.Fatalf("%s logged %d times after one hour, want 2", overLimitEvent, count)
	}
}

func TestRetentionReportsRepeatedDeleteFailureOncePerHour(t *testing.T) {
	const (
		deleteFailedEvent    = "mitm.capture.retention_delete_failed"
		retentionFailedEvent = "mitm.capture.retention_failed"
	)
	directory := t.TempDir()
	stuck := writeHourFile(t, directory, testCaptureHour.Add(-time.Hour), 1)
	stuckWAL := stuck + "-wal"
	if err := os.Remove(stuckWAL); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(stuckWAL, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(stuckWAL, "entry"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	retentionClock := &retentionClock{mu: sync.Mutex{}, now: testCaptureHour}
	logOutput := &retentionLog{mu: sync.Mutex{}, buffer: bytes.Buffer{}}
	store := openRetentionStoreWithLog(
		t,
		capture.Config{
			DBPath:            filepath.Join(directory, "capture.db"),
			Dir:               directory,
			Now:               retentionClock.Now,
			RetentionResolved: true,
			RetentionMaxBytes: 1,
			RetentionInterval: time.Hour,
		},
		slog.New(slog.NewJSONHandler(logOutput, nil)),
	)

	for range 2 {
		store.RunRetentionPass(t.Context())
	}

	requireFileExists(t, stuck)
	if count := logOutput.count(deleteFailedEvent); count != 1 {
		t.Fatalf("%s logged %d times within one hour, want 1", deleteFailedEvent, count)
	}

	if count := logOutput.count(retentionFailedEvent); count != 0 {
		t.Fatalf(
			"%s logged %d times for a reported delete failure, want 0",
			retentionFailedEvent,
			count,
		)
	}

	retentionClock.advance(time.Hour)
	store.RunRetentionPass(t.Context())
	if count := logOutput.count(deleteFailedEvent); count != 2 {
		t.Fatalf("%s logged %d times after one hour, want 2", deleteFailedEvent, count)
	}
}

func TestStateRetentionDeletesOnlyExpiredDriftChecks(t *testing.T) {
	const upstream = "claude-code"
	store := openRetentionStoreWithLog(
		t,
		capture.Config{
			RetentionResolved: true,
			RetentionMaxAge:   time.Hour,
			RetentionMaxBytes: 1,
			RetentionInterval: time.Millisecond,
		},
		slog.New(slog.DiscardHandler),
	)
	old := time.Now().Add(-48 * time.Hour)
	store.RecordShape(capture.DriftShape{
		Timestamp:   old,
		Upstream:    upstream,
		Fingerprint: "fp-old",
	})
	store.RecordCheck(capture.DriftCheck{
		Timestamp: old,
		Upstream:  upstream,
		Diverged:  false,
		Summary:   "ok",
	})
	if err := store.PutBaseline(
		t.Context(),
		capture.BaselineChange{
			Timestamp: old,
			Upstream:  upstream,
			Snapshot:  json.RawMessage(`{"upstream":{"name":"claude-code"},"flavors":[]}`),
			Diffs: []capture.BaselineDiff{
				{
					Upstream:  upstream,
					Flavor:    "f",
					Category:  "header_extra",
					Field:     "x",
					FirstSeen: old,
					LastSeen:  old,
					SeenCount: 1,
				},
			},
		},
	); err != nil {
		t.Fatalf("PutBaseline: %v", err)
	}

	waitStateRetention(t, store, testCountDriftShapesSQL, 1)
	waitStateRetention(t, store, testCountDriftChecksSQL, 1)
	stop := runTestRetention(t, store)
	waitStateRetention(t, store, testCountDriftChecksSQL, 0)
	stop()

	database := openRetentionVerifier(t, store.statePath)

	for _, table := range []string{"drift_shapes", "baselines", "baseline_diffs"} {
		var count int
		query := strings.ReplaceAll(testCountTableSQL, "{{table}}", table)
		if err := database.QueryRow(query).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}

		if count != 1 {
			t.Fatalf("%s row count = %d, want 1", table, count)
		}
	}
}
