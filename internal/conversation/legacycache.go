package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

const legacyCacheFilename = "conversation-index.json"

var errLegacyCacheFormat = errors.New("unsupported conversation cache format")

// legacyCacheFile is the cache of earlier versions, which store the complete
// state in one JSON file. The index reads it and never changes it. An earlier
// version can start from it after a downgrade.
type legacyCacheFile struct {
	// Version is the record shape the writing binary used. A file written before
	// the field existed decodes to zero, which is older than every real version.
	Version            int                                   `json:"version"`
	Records            []Record                              `json:"records"`
	Stamps             map[string]FileStamp                  `json:"stamps"`
	MultiStates        map[string]MultiConversationScanState `json:"multi_conversation_scan_states,omitempty"`
	RefreshCompletedAt time.Time                             `json:"refresh_completed_at,omitzero"`
}

// legacyCachePath returns the JSON file beside the cache database.
func legacyCachePath(cachePath string) string {
	return filepath.Join(filepath.Dir(cachePath), legacyCacheFilename)
}

// loadCache reads the database, or the JSON file if the database does not
// exist. The first refresh stores the imported state in the database.
func loadCache(ctx context.Context, path string) (cacheState, bool, error) {
	state, present, err := readCacheRows(ctx, path)
	if err != nil || present {
		return state, present, err
	}

	return readLegacyCache(ctx, legacyCachePath(path))
}

func readLegacyCache(ctx context.Context, path string) (cacheState, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return emptyCacheState(), false, nil
	}

	if err != nil {
		slog.WarnContext(
			ctx,
			"conversation.index.cache_read_failed",
			"concern",
			"conversation.index",
			"component",
			"conversation",
			"path",
			path,
			"err",
			err,
		)

		return emptyCacheState(), false, fmt.Errorf("read conversation cache: %w", err)
	}

	var cache legacyCacheFile
	if err := json.Unmarshal(data, &cache); err != nil {
		slog.WarnContext(
			ctx,
			"conversation.index.cache_decode_failed",
			"concern",
			"conversation.index",
			"component",
			"conversation",
			"path",
			path,
			"err",
			err,
		)

		return emptyCacheState(), false, fmt.Errorf("decode conversation cache: %w", err)
	}

	if cache.Version != cacheFormatVersion {
		err := fmt.Errorf("%w %d: run clyde daemon hard-reset", errLegacyCacheFormat, cache.Version)
		slog.WarnContext(
			ctx,
			"conversation.index.cache_format_rejected",
			"concern",
			"conversation.index",
			"component",
			"conversation",
			"path",
			path,
			"err",
			err,
		)

		return emptyCacheState(), false, err
	}

	sortRecords(cache.Records)

	return cacheState{
		records:     cache.Records,
		stamps:      cache.Stamps,
		multiStates: cache.MultiStates,
		completedAt: cache.RefreshCompletedAt,
		revision:    "",
	}, true, nil
}
