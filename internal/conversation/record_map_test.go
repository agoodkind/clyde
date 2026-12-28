package conversation

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"goodkind.io/clyde/internal/config"
)

// TestRefreshInstallsTheRecordMapOfTheSortedRecords covers records with equal
// keys. The last record in sort order wins there, and discovery order differs
// from sort order.
func TestRefreshInstallsTheRecordMapOfTheSortedRecords(t *testing.T) {
	t.Parallel()

	const path = "/artifacts/events.jsonl"

	older := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)
	first := Record{ID: "claude:first", ArtifactPath: path, Selector: "a", UpdatedAt: older}
	second := Record{
		ID:           "claude:second",
		ArtifactPath: path,
		Selector:     "b",
		UpdatedAt:    older.Add(time.Hour),
	}
	duplicate := second
	duplicate.ID = "claude:duplicate"
	duplicate.Selector = "a"

	cases := map[string][]Record{
		"distinct keys": {first, second},
		"equal keys":    {first, second, duplicate},
	}

	for name, records := range cases {
		t.Run(
			name,
			func(t *testing.T) {
				t.Parallel()

				registry := NewRegistry()
				registry.Register(&recordingMultiScanParser{
					candidate: ScanCandidate{Path: path, Stamp: FileStamp{Size: 1}},
					result:    MultiConversationScanResult{Records: records},
					found:     true,
				})

				index := NewIndex(registry, config.NewConfigWithDefaults().Conversation)
				index.cachePath = filepath.Join(t.TempDir(), cacheFilename)
				index.retainedPath = filepath.Join(t.TempDir(), retainedFilename)

				if err := index.Refresh(t.Context()); err != nil {
					t.Fatalf("Refresh returned error: %v", err)
				}

				if want := recordsByPath(index.records); !reflect.DeepEqual(
					index.prevRecords,
					want,
				) {
					t.Fatalf("record map = %+v, want %+v", index.prevRecords, want)
				}
			},
		)
	}
}
