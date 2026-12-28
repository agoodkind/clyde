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
	// Each transaction takes the write lock first. SQLite cannot wait when two
	// transactions try to upgrade their read locks.
	sqliteWALWriterQuery = "mode=rwc&_busy_timeout=5000&_txlock=immediate" +
		"&_journal_mode=WAL&_synchronous=NORMAL"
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
	query := sqliteReadOnlyQuery
	if immutable {
		query = sqliteImmutableReadOnlyQuery
	}

	return sqliteDSN(path, query)
}

// SQLiteWALWriterDSN returns a writable SQLite DSN with a write-ahead log.
//
// SQLite with synchronous=NORMAL syncs only when it copies the log into the
// database. A power failure can lose the last transactions, and the database
// stays valid.
//
// Result for the path "/var/index.db":
//
//	"file:///var/index.db?mode=rwc&_busy_timeout=5000&_txlock=immediate"
func SQLiteWALWriterDSN(path string) string {
	return sqliteDSN(path, sqliteWALWriterQuery)
}

// SQLiteFilePaths returns each file that SQLite can create for a database.
//
// The database is the last path. A caller that removes the files in this
// order never leaves a log beside a new database.
//
// Result for the path "a.db":
//
//	[]string{"a.db-wal", "a.db-shm", "a.db-journal", "a.db"}
func SQLiteFilePaths(path string) []string {
	return []string{path + "-wal", path + "-shm", path + "-journal", path}
}

func sqliteDSN(path string, query string) string {
	normalized := strings.ReplaceAll(path, `\`, "/")
	normalized = filepath.ToSlash(normalized)
	if len(normalized) >= 2 && normalized[1] == ':' {
		normalized = "/" + normalized
	}

	return (&url.URL{
		Scheme:   "file",
		Path:     normalized,
		RawQuery: query,
	}).String()
}
