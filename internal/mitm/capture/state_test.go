package capture_test

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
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

//go:embed testdata/legacy_state.sql
var legacyStateSQL string

//go:embed testdata/legacy_state_extra_shape.sql
var legacyStateExtraShapeSQL string

//go:embed testdata/reset_user_version.sql
var resetUserVersionSQL string

//go:embed testdata/legacy_state_changed_baseline.sql
var legacyStateChangedBaselineSQL string

const (
	legacyUpstream    = "claude-code"
	legacyFingerprint = "legacy-shape"
	legacySnapshot    = `{"upstream":{"name":"claude-code"},"flavors":[]}`
	legacyUpdatedAt   = int64(1700000000000000000)
)

func execTestSQL(t *testing.T, path string, query string) {
	t.Helper()
	database, err := sql.Open("sqlite3", "file:"+path+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = database.Close() }()
	if _, err := database.Exec(query); err != nil {
		t.Fatalf("exec test SQL on %s: %v", path, err)
	}
}

func openLegacyStore(t *testing.T, directory string) *capture.Store {
	t.Helper()

	return openLegacyStoreWithLogger(t, directory, nil)
}

func openLegacyStoreWithLogger(
	t *testing.T,
	directory string,
	log *slog.Logger,
) *capture.Store {
	t.Helper()
	databasePath := filepath.Join(directory, "capture.db")
	store, err := capture.Open(
		context.Background(),
		capture.Config{DBPath: databasePath, Dir: directory, LegacyDBPath: databasePath},
		log,
	)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close(context.Background(), "test cleanup") })

	return store
}

func startLegacyStore(t *testing.T, directory string) *capture.Store {
	t.Helper()
	store := openLegacyStore(t, directory)
	if err := store.StartWriter(context.Background()); err != nil {
		t.Fatalf("start capture writer: %v", err)
	}

	return store
}

func assertLegacyBaselineCurrent(t *testing.T, store *capture.Store) {
	t.Helper()
	updatedAt, err := store.CurrentBaselineUpdatedAt(t.Context(), legacyUpstream)
	if err != nil || updatedAt != legacyUpdatedAt {
		t.Fatalf("CurrentBaselineUpdatedAt = %d, err=%v, want %d", updatedAt, err, legacyUpdatedAt)
	}

	hasShapes, err := store.HasShapes(t.Context(), legacyUpstream)
	if err != nil || !hasShapes {
		t.Fatalf("HasShapes = %t, err=%v, want true", hasShapes, err)
	}

	assertLegacyBaseline(t, store)
	assertLegacyShape(t, store, 7)
}

func assertLegacyShape(t *testing.T, store *capture.Store, wantSeenCount int) {
	t.Helper()
	shapes, err := store.ShapesForUpstream(t.Context(), legacyUpstream)
	if err != nil {
		t.Fatal(err)
	}

	if len(shapes) != 1 || shapes[0].Fingerprint != legacyFingerprint {
		t.Fatalf("shapes = %+v, want only %s", shapes, legacyFingerprint)
	}

	if shapes[0].SeenCount != wantSeenCount {
		t.Fatalf("seen_count = %d, want %d", shapes[0].SeenCount, wantSeenCount)
	}
}

func assertLegacyBaseline(t *testing.T, store *capture.Store) {
	t.Helper()
	snapshot, found, err := store.CurrentBaseline(t.Context(), legacyUpstream)
	if err != nil || !found || string(snapshot) != legacySnapshot {
		t.Fatalf("CurrentBaseline = %s, found=%t, err=%v", snapshot, found, err)
	}

	diffs, err := store.BaselineDiffs(t.Context(), legacyUpstream)
	if err != nil {
		t.Fatal(err)
	}

	if len(diffs) != 1 || diffs[0].SeenCount != 2 {
		t.Fatalf("baseline diffs = %+v, want one legacy diff seen twice", diffs)
	}
}

func TestStartWriterCopiesLegacyStateTables(t *testing.T) {
	directory := t.TempDir()
	legacyPath := filepath.Join(directory, "capture.db")
	execTestSQL(t, legacyPath, legacyStateSQL)

	store := startLegacyStore(t, directory)
	assertLegacyBaseline(t, store)
	assertLegacyShape(t, store, 7)

	if err := store.InsertShape(
		t.Context(),
		capture.DriftShape{
			Timestamp:   time.Now(),
			Upstream:    legacyUpstream,
			Fingerprint: legacyFingerprint,
		},
	); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(context.Background(), "test reopen"); err != nil {
		t.Fatal(err)
	}

	execTestSQL(t, legacyPath, legacyStateExtraShapeSQL)
	reopened := startLegacyStore(t, directory)
	assertLegacyBaseline(t, reopened)
	assertLegacyShape(t, reopened, 8)
}

func TestStartWriterRepeatsInterruptedLegacyCopyWithoutDuplicates(t *testing.T) {
	directory := t.TempDir()
	execTestSQL(t, filepath.Join(directory, "capture.db"), legacyStateSQL)

	first := startLegacyStore(t, directory)
	if err := first.Close(context.Background(), "test interrupted copy"); err != nil {
		t.Fatal(err)
	}

	execTestSQL(t, capture.StatePath(directory), resetUserVersionSQL)
	repeated := startLegacyStore(t, directory)
	assertLegacyBaseline(t, repeated)
	assertLegacyShape(t, repeated, 7)
}

func TestDriftReadsUseLegacyCaptureDatabaseBeforeStartWriter(t *testing.T) {
	directory := t.TempDir()
	execTestSQL(t, filepath.Join(directory, "capture.db"), legacyStateSQL)

	store := openLegacyStore(t, directory)
	assertLegacyBaselineCurrent(t, store)

	if _, err := os.Stat(capture.StatePath(directory)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat state.db = %v, want not exist", err)
	}
}

func TestDriftReadsUseStateDatabaseAfterStartWriter(t *testing.T) {
	directory := t.TempDir()
	legacyPath := filepath.Join(directory, "capture.db")
	execTestSQL(t, legacyPath, legacyStateSQL)

	store := startLegacyStore(t, directory)
	execTestSQL(t, legacyPath, legacyStateChangedBaselineSQL)
	assertLegacyBaselineCurrent(t, store)
}

func readBaselineUntilClosed(store *capture.Store, writerDone <-chan struct{}) error {
	for {
		if _, err := store.CurrentBaselineUpdatedAt(
			context.Background(),
			legacyUpstream,
		); err != nil {
			return err
		}

		select {
		case <-writerDone:
			return nil
		default:
		}
	}
}

func TestDriftReadsDuringStartWriterReturnNoError(t *testing.T) {
	const attemptCount = 20
	const readerCount = 4

	for attempt := range attemptCount {
		directory := t.TempDir()
		execTestSQL(t, filepath.Join(directory, "capture.db"), legacyStateSQL)
		store := openLegacyStore(t, directory)

		var started sync.WaitGroup
		var readers sync.WaitGroup
		writerDone := make(chan struct{})

		readErrors := make(chan error, readerCount)
		for range readerCount {
			started.Add(1)
			readers.Go(func() {
				_, firstErr := store.CurrentBaselineUpdatedAt(context.Background(), legacyUpstream)
				started.Done()
				if firstErr != nil {
					readErrors <- firstErr

					return
				}

				readErrors <- readBaselineUntilClosed(store, writerDone)
			})
		}

		started.Wait()
		writerErr := store.StartWriter(context.Background())
		close(writerDone)
		readers.Wait()
		close(readErrors)
		if writerErr != nil {
			t.Fatalf("attempt %d: StartWriter: %v", attempt, writerErr)
		}

		for readErr := range readErrors {
			if readErr != nil {
				t.Fatalf("attempt %d: read during StartWriter: %v", attempt, readErr)
			}
		}
	}
}

func TestDriftReadsWithEmptyLegacyFileReturnEmpty(t *testing.T) {
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "capture.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	assertDriftReadsEmpty(t, openLegacyStore(t, directory), legacyUpstream)
}

func TestDriftReadWithInvalidLegacyFileReturnsError(t *testing.T) {
	directory := t.TempDir()
	invalidContent := []byte(strings.Repeat("not a sqlite database\n", 64))
	if err := os.WriteFile(
		filepath.Join(directory, "capture.db"),
		invalidContent,
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	var logOutput bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logOutput, nil))
	store := openLegacyStoreWithLogger(t, directory, log)

	if _, err := store.CurrentBaselineUpdatedAt(t.Context(), legacyUpstream); err == nil {
		t.Fatal("CurrentBaselineUpdatedAt error = nil, want an error for a non-SQLite legacy file")
	}

	wantWarning := `"level":"WARN","msg":"mitm.capture.query_baseline_updated_at_failed"`
	if !strings.Contains(logOutput.String(), wantWarning) {
		t.Fatalf("log output = %s, want %s", logOutput.String(), wantWarning)
	}
}
