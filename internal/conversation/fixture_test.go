package conversation

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func readCache(path string) (cacheState, bool, error) {
	return readCacheRows(context.Background(), path)
}

func writeCache(
	path string,
	records []Record,
	stamps map[string]FileStamp,
	multiStates map[string]MultiConversationScanState,
	completedAt time.Time,
) error {
	file := newDatabaseFile()
	_, err := writeCacheRows(
		context.Background(),
		&file,
		path,
		emptyCacheState(),
		cacheState{
			records:     records,
			stamps:      stamps,
			multiStates: multiStates,
			completedAt: completedAt,
		},
	)

	return err
}

// writeLegacyCache is the writer of earlier versions.
func writeLegacyCache(t testing.TB, path string, state cacheState) {
	t.Helper()

	data, err := json.MarshalIndent(
		legacyCacheFile{
			Version:            cacheFormatVersion,
			Records:            state.records,
			Stamps:             state.stamps,
			MultiStates:        state.multiStates,
			RefreshCompletedAt: state.completedAt,
		},
		"",
		"  ",
	)
	if err != nil {
		t.Fatal(err)
	}

	writeFixtureFile(t, path, append(data, '\n'))
}

// writeLegacyObserved writes the JSON history of earlier versions.
func writeLegacyObserved(t testing.TB, path string, entries []observedRequest) {
	t.Helper()

	data, err := json.Marshal(observedRequestsFile{
		Version: observedRequestsFormatVersion,
		Entries: entries,
	})
	if err != nil {
		t.Fatal(err)
	}

	writeFixtureFile(t, path, data)
}

func writeFixtureFile(t testing.TB, path string, body []byte) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}
