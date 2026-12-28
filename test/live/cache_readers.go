//go:build live

package live

import (
	"database/sql"
	_ "embed"
	"fmt"

	_ "github.com/mattn/go-sqlite3"

	"goodkind.io/clyde/internal/util"
)

//go:embed testdata/list_cached_ids.sql
var listCachedIDsSQL string

//go:embed testdata/read_cache_revision.sql
var readCacheRevisionSQL string

// readCacheValue returns the single value of query.
func readCacheValue(path string, query string) (string, error) {
	database, err := sql.Open("sqlite3", util.SQLiteReadOnlyDSN(path, false))
	if err != nil {
		return "", fmt.Errorf("open conversation cache: %w", err)
	}
	defer func() { _ = database.Close() }()

	var value string
	if err := database.QueryRow(query).Scan(&value); err != nil {
		return "", fmt.Errorf("read conversation cache: %w", err)
	}

	return value, nil
}
