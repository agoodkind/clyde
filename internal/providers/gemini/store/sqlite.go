package geministore

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3" // Register database/sql driver "sqlite3".
)

//go:embed sqlite_table_exists.sql
var sqliteTableExistsQuery string

var errNilContext = errors.New("nil context")

// FileStamp captures the combined size and newest modification time of a
// provider artifact or SQLite database plus its write-ahead log.
type FileStamp struct {
	Size  int64
	Mtime time.Time
}

// ReadDatabaseStamp combines the main database file and any sibling -wal file
// so commits written to the write-ahead log advance the stamp immediately.
//
// Missing database files return a zero stamp with ok=false and nil error.
//
//	stamp, ok, err := ReadDatabaseStamp(dbPath)
func ReadDatabaseStamp(path string) (FileStamp, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return FileStamp{Size: 0, Mtime: time.Time{}}, false, nil
		}

		slog.Warn(
			"providers.gemini.store.sqlite_stat_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return FileStamp{Size: 0, Mtime: time.Time{}}, false, fmt.Errorf(
			"stat gemini sqlite database %s: %w",
			path,
			err,
		)
	}

	stamp := FileStamp{
		Size:  info.Size(),
		Mtime: info.ModTime(),
	}

	walInfo, walErr := os.Stat(path + "-wal")
	if walErr == nil {
		stamp.Size += walInfo.Size()
		if walInfo.ModTime().After(stamp.Mtime) {
			stamp.Mtime = walInfo.ModTime()
		}
	}

	return stamp, true, nil
}

// OpenReadOnlyDatabase opens an Antigravity SQLite database without mutating
// the database or creating lock files when no active WAL exists.
//
// When a non-empty -wal sibling exists, SQLite opens in read-only mode without
// immutable=1 so queries see uncheckpointed WAL commits.
//
//	database, err := OpenReadOnlyDatabase(ctx, dbPath)
func OpenReadOnlyDatabase(ctx context.Context, path string) (*sql.DB, error) {
	if ctx == nil {
		slog.Warn(
			"providers.gemini.store.sqlite_nil_context",
			"concern",
			concern,
			"path",
			path,
			"err",
			errNilContext,
		)

		return nil, fmt.Errorf("open gemini sqlite database %s: %w", path, errNilContext)
	}

	hasActiveWAL := false
	if walInfo, err := os.Stat(path + "-wal"); err == nil && walInfo.Size() > 0 {
		if _, shmErr := os.Stat(path + "-shm"); shmErr == nil {
			hasActiveWAL = true
		}
	}

	dsn := readOnlyDatabaseDSN(path, !hasActiveWAL)
	database, err := sql.Open("sqlite3", dsn)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.gemini.store.sqlite_open_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return nil, fmt.Errorf("open gemini sqlite database %s: %w", path, err)
	}

	if pingErr := database.PingContext(ctx); pingErr != nil {
		_ = database.Close()
		slog.WarnContext(
			ctx,
			"providers.gemini.store.sqlite_ping_failed",
			"concern",
			concern,
			"path",
			path,
			"has_wal",
			hasActiveWAL,
			"err",
			pingErr,
		)

		return nil, fmt.Errorf("ping gemini sqlite database %s: %w", path, pingErr)
	}

	return database, nil
}

func readOnlyDatabaseDSN(path string, immutable bool) string {
	normalized := strings.ReplaceAll(path, `\`, "/")
	normalized = filepath.ToSlash(normalized)
	if len(normalized) >= 2 && normalized[1] == ':' {
		normalized = "/" + normalized
	}

	query := "mode=ro&_busy_timeout=5000"
	if immutable {
		query = "mode=ro&immutable=1&_busy_timeout=5000"
	}

	return (&url.URL{
		Scheme:   "file",
		Path:     normalized,
		RawQuery: query,
	}).String()
}

// TableExists reports whether one named table exists in the SQLite database.
//
// Schema checks let readers skip optional tables in older Antigravity
// databases without failing the entire conversation load.
//
//	exists, err := TableExists(ctx, database, "parent_references")
func TableExists(ctx context.Context, database *sql.DB, table string) (bool, error) {
	var count int
	err := database.QueryRowContext(ctx, sqliteTableExistsQuery, table).Scan(&count)
	if err != nil {
		slog.WarnContext(
			ctx,
			"providers.gemini.store.sqlite_master_query_failed",
			"concern",
			concern,
			"table",
			table,
			"err",
			err,
		)

		return false, fmt.Errorf("query sqlite_master for %s: %w", table, err)
	}

	return count > 0, nil
}
