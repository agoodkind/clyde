package capture

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	hourFileDirectoryName = "capture"
	hourFilePrefix        = "capture-"
	hourFileSuffix        = ".db"
	hourFileLayout        = "2006010215"
	hourFileDirectoryMode = os.FileMode(0o700)
)

//go:embed sql/log_limit.sql
var logLimitSQL string

type hourFile struct {
	Path string
	Hour time.Time
}

func hourFileName(t time.Time) string {
	return hourFilePrefix + t.UTC().Format(hourFileLayout) + hourFileSuffix
}

func hourFileDirectory(dir string) string {
	return filepath.Join(dir, hourFileDirectoryName)
}

func parseHourFileName(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, hourFilePrefix) || !strings.HasSuffix(name, hourFileSuffix) {
		return time.Time{}, false
	}

	stamp := strings.TrimSuffix(strings.TrimPrefix(name, hourFilePrefix), hourFileSuffix)
	if len(stamp) != len(hourFileLayout) {
		return time.Time{}, false
	}

	hour, err := time.ParseInLocation(hourFileLayout, stamp, time.UTC)
	if err != nil {
		return time.Time{}, false
	}

	return hour, true
}

func listHourFiles(dir string, log *slog.Logger) ([]hourFile, error) {
	directory := hourFileDirectory(dir)
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		log.Warn("mitm.capture.list_hour_files_failed", "path", directory, "err", err)

		return nil, fmt.Errorf("capture: list hour files in %s: %w", directory, err)
	}

	files := make([]hourFile, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		hour, ok := parseHourFileName(entry.Name())
		if !ok {
			continue
		}

		files = append(files, hourFile{Path: filepath.Join(directory, entry.Name()), Hour: hour})
	}

	slices.SortFunc(files, func(left, right hourFile) int { return left.Hour.Compare(right.Hour) })

	return files, nil
}

// SegmentDirectory returns the hour file folder in a capture directory.
//
// The capture writer creates each hour file in this folder.
//
//	SegmentDirectory("/var/state/clyde/mitm") == "/var/state/clyde/mitm/capture"
func SegmentDirectory(dir string) string {
	return hourFileDirectory(dir)
}

// SegmentPath returns the hour file path for the UTC hour that contains hour.
//
// The capture writer stores each exchange in the hour file for its write time.
//
//	path := SegmentPath("/var/state/clyde/mitm", time.Date(2026, 12, 6, 10, 30, 0, 0, time.UTC))
//	fmt.Println(path) // /var/state/clyde/mitm/capture/capture-2026120610.db
func SegmentPath(dir string, hour time.Time) string {
	return filepath.Join(hourFileDirectory(dir), hourFileName(hour))
}

// SegmentPaths returns the capture hour file paths in a capture directory.
//
// SegmentPaths sorts the paths newest first and returns an empty list when the
// capture folder does not exist.
//
//	<dir>/capture/capture-2026120611.db
//	<dir>/capture/capture-2026120610.db
func SegmentPaths(dir string) ([]string, error) {
	files, err := listHourFiles(dir, slog.Default())
	if err != nil {
		return nil, err
	}

	paths := make([]string, 0, len(files))
	for _, file := range slices.Backward(files) {
		paths = append(paths, file.Path)
	}

	return paths, nil
}

// CurrentSegmentPath returns the open capture database path.
//
// It returns an empty string before StartWriter opens the database.
//
//	<dir>/capture/capture-2026120611.db
//	<dir>/capture.db
func (s *Store) CurrentSegmentPath() string {
	s.segmentMu.RLock()
	defer s.segmentMu.RUnlock()

	return s.segmentPath
}

// needsSegment returns the hour of the next record, and whether the open file
// belongs to a different hour.
func (s *Store) needsSegment() (time.Time, bool) {
	if s.fixedPath != "" {
		return s.segmentHour, false
	}

	hour := s.currentHour()

	return hour, !hour.Equal(s.segmentHour)
}

func (s *Store) openNextSegment(ctx context.Context, rec Record, hour time.Time) bool {
	if err := s.rotateSegment(ctx, hour); err != nil {
		s.log.WarnContext(
			ctx,
			"mitm.capture.dropped",
			"reason",
			"rotate_failed",
			"host",
			rec.Host,
			"path",
			rec.Path,
			"err",
			err,
		)

		return false
	}

	return true
}

func (s *Store) currentHour() time.Time {
	return s.cfg.Now().UTC().Truncate(time.Hour)
}

func (s *Store) openSegment(
	ctx context.Context,
	hour time.Time,
	timings *openTimings,
) (*sql.DB, string, error) {
	path := s.fixedPath
	if path == "" {
		path = SegmentPath(s.cfg.Dir, hour)
	}

	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, hourFileDirectoryMode); err != nil {
		s.log.WarnContext(ctx, "mitm.capture.hour_directory_failed", "path", directory, "err", err)

		return nil, "", fmt.Errorf("capture: create hour file directory %s: %w", directory, err)
	}

	database, err := sql.Open("sqlite3", writerDSN(path))
	if err != nil {
		s.log.WarnContext(ctx, "mitm.capture.open_writer_failed", "path", path, "err", err)

		return nil, "", fmt.Errorf("capture: open sqlite %s: %w", path, err)
	}

	database.SetMaxOpenConns(1)
	if err := applyCaptureSchema(ctx, database, s.log, timings); err != nil {
		_ = database.Close()

		return nil, "", err
	}

	// A larger log writes a page that changed several times only once.
	if _, err := database.ExecContext(ctx, logLimitSQL); err != nil {
		s.log.WarnContext(ctx, "mitm.capture.log_limit_failed", "path", path, "err", err)
	}

	if err := os.Chmod(path, dbFileMode); err != nil {
		s.log.WarnContext(ctx, "mitm.capture.chmod_failed", "path", path, "err", err)
	}

	return database, path, nil
}

func (s *Store) swapSegment(
	database *sql.DB,
	pieces *pieceWriter,
	hour time.Time,
	path string,
) (*sql.DB, string) {
	previous := s.db
	previousPath := s.segmentPath
	s.db = database
	s.pieces = pieces
	s.segmentHour = hour
	s.segmentPath = path
	s.noteWrite()

	return previous, previousPath
}

func (s *Store) releasePreviousSegment(ctx context.Context, previous *sql.DB, previousPath string) {
	if previous == nil {
		return
	}

	if _, err := previous.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		s.log.WarnContext(
			ctx,
			"mitm.capture.rotate_checkpoint_failed",
			"path",
			previousPath,
			"err",
			err,
		)
	}

	if err := previous.Close(); err != nil {
		s.log.WarnContext(ctx, "mitm.capture.rotate_close_failed", "path", previousPath, "err", err)
	}
}

func (s *Store) rotateSegment(ctx context.Context, hour time.Time) error {
	timings := &openTimings{steps: nil}
	s.segmentMu.Lock()
	database, path, err := s.openSegment(ctx, hour, timings)
	if err != nil {
		s.segmentMu.Unlock()

		return err
	}

	pieces, err := newPieceWriter(ctx, database)
	if err != nil {
		s.segmentMu.Unlock()
		_ = database.Close()

		return err
	}

	previous, previousPath := s.swapSegment(database, pieces, hour, path)
	s.segmentMu.Unlock()

	s.releasePreviousSegment(ctx, previous, previousPath)
	timings.log(ctx, s.log, path)

	return nil
}
