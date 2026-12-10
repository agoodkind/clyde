package util

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const (
	sqliteReadOnlyQuery          = "mode=ro&_busy_timeout=5000"
	sqliteImmutableReadOnlyQuery = "mode=ro&immutable=1&_busy_timeout=5000"
)

// SQLiteHasActiveWAL reports whether a database has an active write-ahead log.
//
// SQLiteHasActiveWAL returns true when the -wal file has content and the -shm
// file exists next to path.
//
//	hasWAL := util.SQLiteHasActiveWAL("/var/state/capture.db")
//	dsn := util.SQLiteReadOnlyDSN("/var/state/capture.db", !hasWAL)
//	fmt.Println(strings.Contains(dsn, "immutable=1") == !hasWAL) // true
func SQLiteHasActiveWAL(path string) bool {
	walInfo, err := os.Stat(path + "-wal")
	if err != nil || walInfo.Size() == 0 {
		return false
	}

	_, err = os.Stat(path + "-shm")

	return err == nil
}

// SQLiteReadOnlyDSN returns a read-only SQLite DSN for a database path.
//
// SQLiteReadOnlyDSN adds immutable=1 when immutable is true. A reader that
// needs uncheckpointed write-ahead log commits passes false.
//
//	dsn := util.SQLiteReadOnlyDSN("/var/state/capture.db", true)
//	fmt.Println(dsn) // file:///var/state/capture.db?mode=ro&immutable=1&_busy_timeout=5000
func SQLiteReadOnlyDSN(path string, immutable bool) string {
	normalized := strings.ReplaceAll(path, `\`, "/")
	normalized = filepath.ToSlash(normalized)
	if len(normalized) >= 2 && normalized[1] == ':' {
		normalized = "/" + normalized
	}

	query := sqliteReadOnlyQuery
	if immutable {
		query = sqliteImmutableReadOnlyQuery
	}

	return (&url.URL{
		Scheme:   "file",
		Path:     normalized,
		RawQuery: query,
	}).String()
}
