package conversation

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/util"
)

const cacheFilename = "conversation-index.db"

// CachePath returns the database of conversation records and scan offsets.
//
// The file is in the cache folder, because a scan can derive it again.
//
// Result without XDG_CACHE_HOME:
//
//	"/home/user/.cache/clyde/conversation-index.db"
func CachePath() string {
	return filepath.Join(config.GlobalCacheDir(), cacheFilename)
}

// CacheFilePaths returns the path of each file that belongs to the cache.
//
// The index imports the JSON file of earlier versions when the database does
// not exist. A reset must delete both.
//
// Example paths in the result:
//
//	"/home/user/.cache/clyde/conversation-index.db"
//	"/home/user/.cache/clyde/conversation-index.db-wal"
//	"/home/user/.cache/clyde/conversation-index.json"
func CacheFilePaths() []string {
	path := CachePath()

	return append(util.SQLiteFilePaths(path), path+databaseLockSuffix, legacyCachePath(path))
}

// CachePresent reports whether an earlier refresh saved a cache.
//
// It accepts the database and the JSON file of earlier versions.
//
// Result for a folder that contains only conversation-index.json:
//
//	true, nil
func CachePresent() (bool, error) {
	path := CachePath()

	for _, current := range []string{path, legacyCachePath(path)} {
		_, err := os.Stat(current)
		if err == nil {
			return true, nil
		}

		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn(
				"conversation.index.cache_inspect_failed",
				"concern",
				"conversation.index",
				"component",
				"conversation",
				"path",
				current,
				"err",
				err,
			)

			return false, fmt.Errorf("inspect conversation cache %s: %w", current, err)
		}
	}

	return false, nil
}
