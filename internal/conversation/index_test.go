//go:build clyde_unit

package conversation

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestListUsesCacheAndDoesNotForceDebouncedScan(t *testing.T) {
	t.Parallel()

	scanCalls := 0
	idx := &Index{
		mu:           sync.Mutex{},
		registry:     NewRegistry(),
		records:      nil,
		prevRecords:  nil,
		prevStamps:   nil,
		loaded:       false,
		refreshing:   false,
		lastRefresh:  time.Now(),
		cachePath:    filepath.Join(t.TempDir(), cacheFilename),
		retainedPath: filepath.Join(t.TempDir(), retainedFilename),
		debounce:     time.Hour,
		scanProvider: func(context.Context, *Registry, scanCache) (scanResult, error) {
			scanCalls++

			return scanResult{
				records: []Record{
					{
						ID:            "claude:cached",
						Provider:      ProviderClaude,
						NativeID:      "cached",
						Title:         "cached",
						WorkspaceRoot: "",
						ArtifactPath:  "/tmp/cached.jsonl",
						ArtifactKind:  "transcript",
						Model:         "",
						CreatedAt:     time.Time{},
						UpdatedAt:     time.Time{},
						SizeBytes:     0,
						Archived:      false,
					},
				},
				stamps: nil,
			}, nil
		},
	}

	records, err := idx.List(context.Background())
	if err != nil {
		t.Fatalf("list conversations: %v", err)
	}

	if len(records) != 0 {
		t.Fatalf("records = %d, want empty cold cache result", len(records))
	}

	if scanCalls != 0 {
		t.Fatalf("scan calls after List = %d, want no synchronous scan", scanCalls)
	}
}
