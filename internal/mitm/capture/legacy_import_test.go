package capture

import (
	"context"
	_ "embed"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

//go:embed testdata/legacy_import/legacy_capture.sql
var legacyCaptureFixtureSQL string

//go:embed testdata/legacy_import/legacy_capture_old_columns.sql
var legacyCaptureOldColumnsFixtureSQL string

//go:embed testdata/legacy_import/imported_exchanges.sql
var importedExchangesSQL string

//go:embed testdata/legacy_import/row_counts.sql
var hourFileRowCountsSQL string

//go:embed testdata/legacy_import/forget_progress.sql
var forgetLegacyImportProgressSQL string

//go:embed testdata/legacy_import/state_user_version_1.sql
var stateUserVersionOneSQL string

//go:embed testdata/legacy_import/legacy_capture_newer_row.sql
var legacyCaptureNewerRowSQL string

//go:embed testdata/legacy_import/delete_legacy_request_3.sql
var deleteLegacyRequestThreeSQL string

var (
	legacyImportNow         = time.Date(2026, time.December, 6, 12, 30, 0, 0, time.UTC)
	legacyImportEarlierHour = time.Date(2026, time.December, 6, 10, 0, 0, 0, time.UTC)
	legacyImportLaterHour   = time.Date(2026, time.December, 6, 11, 0, 0, 0, time.UTC)
)

type importedExchange struct {
	legacyRequestID int64
	requestID       string
	conversationID  string
	requestBody     string
	responseBody    string
	format          string
	callID          string
	orderingText    string
	inputEncoding   string
}

type hourFileRowCounts struct {
	requests      int
	bodies        int
	decodedBodies int
	toolEvents    int
}

func legacyFixtureExchange(legacyID int64, suffix string) importedExchange {
	return importedExchange{
		legacyRequestID: legacyID,
		requestID:       "request-" + suffix,
		conversationID:  "conversation-" + suffix,
		requestBody:     "request-" + suffix,
		responseBody:    "response-" + suffix,
		format:          "format-" + suffix,
		callID:          "call-" + suffix,
		orderingText:    suffix,
		inputEncoding:   "json",
	}
}

func setLegacyImportBatchSize(t *testing.T, size int) {
	t.Helper()
	previous := legacyImportBatchSize
	legacyImportBatchSize = size
	t.Cleanup(func() { legacyImportBatchSize = previous })
}

func setLegacyImportWait(t *testing.T, wait func(context.Context, <-chan struct{})) {
	t.Helper()
	previous := legacyImportWait
	legacyImportWait = wait
	t.Cleanup(func() { legacyImportWait = previous })
}

func skipLegacyImportWait(context.Context, <-chan struct{}) {}

func execFixture(t *testing.T, path string, query string) {
	t.Helper()
	fixtureDatabase := openVerifier(t, path)
	if _, err := fixtureDatabase.Exec(query); err != nil {
		t.Fatalf("write fixture to %s: %v", path, err)
	}

	if err := fixtureDatabase.Close(); err != nil {
		t.Fatalf("close fixture %s: %v", path, err)
	}
}

func legacyImportConfig(t *testing.T, directory string, fixture string, cfg Config) Config {
	t.Helper()
	legacyPath := filepath.Join(directory, "capture.db")
	execFixture(t, legacyPath, fixture)
	cfg.DBPath = legacyPath
	cfg.Dir = directory
	cfg.LegacyDBPath = legacyPath
	cfg.Now = func() time.Time { return legacyImportNow }

	return cfg
}

func openLegacyImportStore(
	t *testing.T,
	directory string,
	fixture string,
	cfg Config,
) (*Store, string) {
	t.Helper()
	cfg = legacyImportConfig(t, directory, fixture, cfg)

	return openTestStore(t, cfg), cfg.LegacyDBPath
}

type recordedLogEvent struct {
	level   slog.Level
	message string
}

type logEventRecorder struct {
	mu     sync.Mutex
	events []recordedLogEvent
}

func (r *logEventRecorder) Enabled(context.Context, slog.Level) bool {
	return true
}

func (r *logEventRecorder) Handle(_ context.Context, record slog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.events = append(r.events, recordedLogEvent{level: record.Level, message: record.Message})

	return nil
}

func (r *logEventRecorder) WithAttrs([]slog.Attr) slog.Handler {
	return r
}

func (r *logEventRecorder) WithGroup(string) slog.Handler {
	return r
}

func (r *logEventRecorder) count(level slog.Level, message string) int {
	r.mu.Lock()
	defer r.mu.Unlock()

	matches := 0

	for _, event := range r.events {
		if event.level == level && event.message == message {
			matches++
		}
	}

	return matches
}

func readImportedExchanges(t *testing.T, path string) []importedExchange {
	t.Helper()
	rows, err := openVerifier(t, path).Query(importedExchangesSQL)
	if err != nil {
		t.Fatalf("read imported exchanges from %s: %v", path, err)
	}

	defer func() { _ = rows.Close() }()
	var exchanges []importedExchange

	for rows.Next() {
		var exchange importedExchange
		if err := rows.Scan(
			&exchange.legacyRequestID,
			&exchange.requestID,
			&exchange.conversationID,
			&exchange.requestBody,
			&exchange.responseBody,
			&exchange.format,
			&exchange.callID,
			&exchange.orderingText,
			&exchange.inputEncoding,
		); err != nil {
			t.Fatalf("scan imported exchange from %s: %v", path, err)
		}

		exchanges = append(exchanges, exchange)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("read imported exchanges from %s: %v", path, err)
	}

	return exchanges
}

func assertHourFile(
	t *testing.T,
	directory string,
	hour time.Time,
	want []importedExchange,
) {
	t.Helper()
	path := SegmentPath(directory, hour)
	var counts hourFileRowCounts
	if err := openVerifier(t, path).QueryRow(hourFileRowCountsSQL).Scan(
		&counts.requests,
		&counts.bodies,
		&counts.decodedBodies,
		&counts.toolEvents,
	); err != nil {
		t.Fatalf("count rows in %s: %v", path, err)
	}

	wantCounts := hourFileRowCounts{
		requests:      len(want),
		bodies:        2 * len(want),
		decodedBodies: len(want),
		toolEvents:    len(want),
	}
	if counts != wantCounts {
		t.Fatalf("%s row counts = %+v, want %+v", path, counts, wantCounts)
	}

	got := readImportedExchanges(t, path)
	if len(got) != len(want) {
		t.Fatalf("%s exchanges = %+v, want %+v", path, got, want)
	}

	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("%s exchange %d = %+v, want %+v", path, index, got[index], want[index])
		}
	}
}

func assertHourFileMissing(t *testing.T, directory string, hour time.Time) {
	t.Helper()
	path := SegmentPath(directory, hour)
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat %s = %v, want missing hour file", path, err)
	}
}

func assertLegacyImportCompleted(
	t *testing.T,
	store *Store,
	legacyPath string,
	wantRows int64,
	wantStop legacyImportStop,
) {
	t.Helper()
	progress, err := store.readLegacyImportProgress(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if !progress.completed || progress.rowsImported != wantRows || progress.stopReason != wantStop {
		t.Fatalf(
			"progress = %+v, want completed with %d rows and stop reason %s",
			progress,
			wantRows,
			wantStop,
		)
	}

	for _, suffix := range legacyDatabaseFileSuffixes {
		if _, err := os.Stat(legacyPath + suffix); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("stat %s = %v, want deleted legacy file", legacyPath+suffix, err)
		}
	}
}

func TestLegacyImportSplitsByHourAndResumes(t *testing.T) {
	setLegacyImportBatchSize(t, 2)
	directory := t.TempDir()
	store, legacyPath := openLegacyImportStore(t, directory, legacyCaptureFixtureSQL, Config{})
	interruptedContext, cancel := context.WithCancel(t.Context())
	defer cancel()

	setLegacyImportWait(t, func(context.Context, <-chan struct{}) { cancel() })
	if err := store.RunLegacyImport(interruptedContext); err != nil {
		t.Fatalf("interrupted RunLegacyImport: %v", err)
	}

	progress, err := store.readLegacyImportProgress(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if progress.completed || progress.rowsImported != 2 || progress.cursorRequestID.Int64 != 2 {
		t.Fatalf("progress after first batch = %+v, want 2 rows below request 2", progress)
	}

	if _, err := os.Stat(legacyPath); err != nil {
		t.Fatalf("stat legacy file after first batch: %v", err)
	}

	assertHourFileMissing(t, directory, legacyImportEarlierHour)
	setLegacyImportWait(t, skipLegacyImportWait)
	if err := store.RunLegacyImport(t.Context()); err != nil {
		t.Fatalf("resumed RunLegacyImport: %v", err)
	}

	assertHourFile(
		t,
		directory,
		legacyImportLaterHour,
		[]importedExchange{legacyFixtureExchange(3, "3"), legacyFixtureExchange(2, "2")},
	)
	assertHourFile(
		t,
		directory,
		legacyImportEarlierHour,
		[]importedExchange{legacyFixtureExchange(1, "1")},
	)
	assertHourFile(t, directory, legacyImportNow, nil)
	assertLegacyImportCompleted(t, store, legacyPath, 3, legacyImportStopExhausted)
}

func TestLegacyImportIgnoresRowsAboveSavedUpperBound(t *testing.T) {
	setLegacyImportBatchSize(t, 2)
	directory := t.TempDir()
	store, legacyPath := openLegacyImportStore(t, directory, legacyCaptureFixtureSQL, Config{})
	interruptedContext, cancel := context.WithCancel(t.Context())
	defer cancel()

	setLegacyImportWait(t, func(context.Context, <-chan struct{}) { cancel() })
	if err := store.RunLegacyImport(interruptedContext); err != nil {
		t.Fatalf("interrupted RunLegacyImport: %v", err)
	}

	progress, err := store.readLegacyImportProgress(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if progress.maxRequestID.Int64 != 3 {
		t.Fatalf("saved max request id = %+v, want 3", progress.maxRequestID)
	}

	execFixture(t, legacyPath, legacyCaptureNewerRowSQL)
	setLegacyImportWait(t, skipLegacyImportWait)
	if err := store.RunLegacyImport(t.Context()); err != nil {
		t.Fatalf("resumed RunLegacyImport: %v", err)
	}

	assertHourFile(
		t,
		directory,
		legacyImportLaterHour,
		[]importedExchange{legacyFixtureExchange(3, "3"), legacyFixtureExchange(2, "2")},
	)
	assertHourFile(
		t,
		directory,
		legacyImportEarlierHour,
		[]importedExchange{legacyFixtureExchange(1, "1")},
	)
	assertLegacyImportCompleted(t, store, legacyPath, 3, legacyImportStopExhausted)
}

func TestLegacyImportKeepsLegacyFileOnCountMismatch(t *testing.T) {
	const mismatchEvent = "mitm.capture.legacy_import_mismatch"
	setLegacyImportBatchSize(t, 2)
	directory := t.TempDir()
	cfg := legacyImportConfig(t, directory, legacyCaptureFixtureSQL, Config{})
	recorder := &logEventRecorder{mu: sync.Mutex{}, events: nil}
	store, err := Open(t.Context(), cfg, slog.New(recorder))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	t.Cleanup(func() { _ = store.Close(context.Background(), "test cleanup") })
	if err := store.StartWriter(t.Context()); err != nil {
		t.Fatalf("StartWriter: %v", err)
	}

	interruptedContext, cancel := context.WithCancel(t.Context())
	defer cancel()

	setLegacyImportWait(t, func(context.Context, <-chan struct{}) { cancel() })
	if err := store.RunLegacyImport(interruptedContext); err != nil {
		t.Fatalf("interrupted RunLegacyImport: %v", err)
	}

	legacyWriter := openVerifier(t, cfg.LegacyDBPath)
	if _, err := legacyWriter.Exec(deleteLegacyRequestThreeSQL); err != nil {
		t.Fatalf("delete legacy request 3: %v", err)
	}

	setLegacyImportWait(t, skipLegacyImportWait)
	if err := store.RunLegacyImport(t.Context()); err != nil {
		t.Fatalf("resumed RunLegacyImport: %v", err)
	}

	for _, suffix := range []string{walFileSuffix, shmFileSuffix, mainFileSuffix} {
		if _, err := os.Stat(cfg.LegacyDBPath + suffix); err != nil {
			t.Fatalf("stat %s after mismatch: %v", cfg.LegacyDBPath+suffix, err)
		}
	}

	progress, err := store.readLegacyImportProgress(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if progress.completed || progress.rowsImported != 3 ||
		progress.stopReason != legacyImportStopExhausted {
		t.Fatalf("progress = %+v, want 3 rows, stop reason exhausted, not completed", progress)
	}

	if count := recorder.count(slog.LevelError, mismatchEvent); count != 1 {
		t.Fatalf("%s logged %d times at Error, want 1", mismatchEvent, count)
	}
}

func TestLegacyImportSkipsRowsCopiedBeforeLostProgress(t *testing.T) {
	setLegacyImportBatchSize(t, 2)
	directory := t.TempDir()
	store, legacyPath := openLegacyImportStore(t, directory, legacyCaptureFixtureSQL, Config{})
	interruptedContext, cancel := context.WithCancel(t.Context())
	defer cancel()

	setLegacyImportWait(t, func(context.Context, <-chan struct{}) { cancel() })
	if err := store.RunLegacyImport(interruptedContext); err != nil {
		t.Fatalf("interrupted RunLegacyImport: %v", err)
	}

	if _, err := openVerifier(t, StatePath(directory)).Exec(
		forgetLegacyImportProgressSQL,
	); err != nil {
		t.Fatalf("forget legacy import progress: %v", err)
	}

	setLegacyImportWait(t, skipLegacyImportWait)
	if err := store.RunLegacyImport(t.Context()); err != nil {
		t.Fatalf("repeated RunLegacyImport: %v", err)
	}

	assertHourFile(
		t,
		directory,
		legacyImportLaterHour,
		[]importedExchange{legacyFixtureExchange(3, "3"), legacyFixtureExchange(2, "2")},
	)
	assertHourFile(
		t,
		directory,
		legacyImportEarlierHour,
		[]importedExchange{legacyFixtureExchange(1, "1")},
	)
	assertLegacyImportCompleted(t, store, legacyPath, 3, legacyImportStopExhausted)
}

func TestLegacyImportStopsAtMaxAgeAndCompletes(t *testing.T) {
	setLegacyImportWait(t, skipLegacyImportWait)
	directory := t.TempDir()
	store, legacyPath := openLegacyImportStore(
		t,
		directory,
		legacyCaptureFixtureSQL,
		Config{RetentionMaxAge: 90 * time.Minute},
	)

	if err := store.RunLegacyImport(t.Context()); err != nil {
		t.Fatalf("RunLegacyImport: %v", err)
	}

	assertHourFile(
		t,
		directory,
		legacyImportLaterHour,
		[]importedExchange{legacyFixtureExchange(3, "3"), legacyFixtureExchange(2, "2")},
	)
	assertHourFileMissing(t, directory, legacyImportEarlierHour)
	assertLegacyImportCompleted(t, store, legacyPath, 2, legacyImportStopMaxAge)
}

func TestLegacyImportStopsAtMaxBytesAndCompletes(t *testing.T) {
	setLegacyImportBatchSize(t, 2)
	setLegacyImportWait(t, skipLegacyImportWait)
	directory := t.TempDir()
	store, legacyPath := openLegacyImportStore(t, directory, legacyCaptureFixtureSQL, Config{})
	currentBytes, err := captureFilesBytes(directory, slog.Default())
	if err != nil {
		t.Fatal(err)
	}

	store.cfg.RetentionMaxBytes = currentBytes
	if err := store.RunLegacyImport(t.Context()); err != nil {
		t.Fatalf("RunLegacyImport: %v", err)
	}

	assertHourFile(
		t,
		directory,
		legacyImportLaterHour,
		[]importedExchange{legacyFixtureExchange(3, "3"), legacyFixtureExchange(2, "2")},
	)
	assertHourFileMissing(t, directory, legacyImportEarlierHour)
	assertLegacyImportCompleted(t, store, legacyPath, 2, legacyImportStopMaxBytes)
}

func TestLegacyImportDefaultsColumnsMissingFromOlderLegacyFiles(t *testing.T) {
	setLegacyImportWait(t, skipLegacyImportWait)
	directory := t.TempDir()
	store, legacyPath := openLegacyImportStore(
		t,
		directory,
		legacyCaptureOldColumnsFixtureSQL,
		Config{},
	)

	if err := store.RunLegacyImport(t.Context()); err != nil {
		t.Fatalf("RunLegacyImport: %v", err)
	}

	assertHourFile(
		t,
		directory,
		legacyImportLaterHour,
		[]importedExchange{
			{
				legacyRequestID: 1,
				requestID:       "request-old",
				conversationID:  "",
				requestBody:     "request-old",
				responseBody:    "response-old",
				format:          "format-old",
				callID:          "call-old",
				orderingText:    "5",
				inputEncoding:   "",
			},
		},
	)
	assertLegacyImportCompleted(t, store, legacyPath, 1, legacyImportStopExhausted)
}

func TestLegacyImportRunsAfterVersionOneStateUpgrade(t *testing.T) {
	setLegacyImportWait(t, skipLegacyImportWait)
	directory := t.TempDir()
	statePath := StatePath(directory)
	execFixture(t, statePath, stateSchemaSQL)
	execFixture(t, statePath, stateUserVersionOneSQL)
	store, legacyPath := openLegacyImportStore(t, directory, legacyCaptureFixtureSQL, Config{})

	if err := store.RunLegacyImport(t.Context()); err != nil {
		t.Fatalf("RunLegacyImport: %v", err)
	}

	assertLegacyImportCompleted(t, store, legacyPath, 3, legacyImportStopExhausted)
	version, err := readUserVersion(t.Context(), openVerifier(t, statePath))
	if err != nil {
		t.Fatal(err)
	}

	if version != stateSchemaVersion {
		t.Fatalf("state user_version = %d, want %d", version, stateSchemaVersion)
	}
}
