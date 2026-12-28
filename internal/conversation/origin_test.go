package conversation

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// staleIndexServingCache serves a written cache through the public read boundary.
func staleIndexServingCache(t *testing.T, cacheBody string, includeSubagents bool) *Index {
	t.Helper()
	cachePath := filepath.Join(t.TempDir(), cacheFilename)
	if err := os.WriteFile(legacyCachePath(cachePath), []byte(cacheBody), 0o600); err != nil {
		t.Fatalf("write conversation cache: %v", err)
	}

	return &Index{
		mu:               sync.Mutex{},
		includeSubagents: includeSubagents,
		registry:         NewRegistry(),
		records:          nil,
		prevRecords:      nil,
		prevStamps:       nil,
		loaded:           false,
		refreshing:       false,
		lastRefresh:      time.Now(),
		cachePath:        cachePath,
		retainedPath:     filepath.Join(filepath.Dir(cachePath), retainedFilename),
		debounce:         time.Hour,
		scanProvider: func(context.Context, *Registry, scanCache) (scanResult, error) {
			t.Error("scan ran; the test asserts what the cached records decode to")
			return scanResult{records: nil, stamps: nil}, nil
		},
	}
}

func TestListKeepsUnclassifiedCachedRecordsVisible(t *testing.T) {
	t.Parallel()
	cacheBody := fmt.Sprintf(
		`{"version":%d,"records":[{"id":"claude:legacy","provider":"claude","native_id":"legacy","title":"unclassified","workspace_root":"/repo","artifact_path":"/repo/legacy.jsonl","artifact_kind":"transcript","model":"","created_at":"2026-05-01T10:00:00Z","updated_at":"2026-05-01T10:00:00Z","size_bytes":10,"archived":false}],"stamps":{}}`,
		cacheFormatVersion,
	)

	idx := staleIndexServingCache(t, cacheBody, false)

	records, err := idx.List(context.Background())
	if err != nil {
		t.Fatalf("list conversations: %v", err)
	}

	if len(records) != 1 {
		t.Fatalf("records = %d, want the one cached record", len(records))
	}

	if records[0].ID != "claude:legacy" {
		t.Fatalf("id = %q, want claude:legacy", records[0].ID)
	}

	// An unclassified record remains visible when the subagent filter is enabled.
	if records[0].Origin != OriginUnspecified {
		t.Fatalf("origin = %q, want unspecified", records[0].Origin)
	}

	if records[0].IsSubagent() {
		t.Fatalf("IsSubagent = true, want false for an unclassified record")
	}
}

// TestWrittenCacheRoundTripsOrigin proves that the cache stores the origin of
// each conversation. A changed setting needs no new scan.
func TestWrittenCacheRoundTripsOrigin(t *testing.T) {
	t.Parallel()
	cachePath := filepath.Join(t.TempDir(), cacheFilename)
	written := []Record{
		{
			ID:            "claude:agent",
			Provider:      ProviderClaude,
			NativeID:      "agent",
			Lineage:       nil,
			Origin:        OriginSubagent,
			Title:         "dispatched work",
			WorkspaceRoot: "/repo",
			ArtifactPath:  "/repo/agent.jsonl",
			ArtifactKind:  "transcript",
			Model:         "",
			CreatedAt:     time.Time{},
			UpdatedAt:     time.Time{},
			SizeBytes:     0,
			Archived:      false,
		},
	}
	completedAt := time.Unix(100, 0).UTC()
	if err := writeCache(cachePath, written, nil, nil, completedAt); err != nil {
		t.Fatalf("write conversation cache: %v", err)
	}

	roundTripped, present, err := readCache(cachePath)
	if err != nil {
		t.Fatalf("re-read conversation cache: %v", err)
	}

	if len(roundTripped.stamps) != 0 {
		t.Fatalf("stamps = %v, want none; none were written", roundTripped.stamps)
	}

	if !present || !roundTripped.completedAt.Equal(completedAt) {
		t.Fatalf("cache metadata = present %t completed %v", present, roundTripped.completedAt)
	}

	if len(roundTripped.records) != 1 || !roundTripped.records[0].IsSubagent() {
		t.Fatalf("re-read records = %#v, want the subagent origin preserved", roundTripped.records)
	}
}

func TestReadCacheRejectsUnsupportedFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversation-index.json")
	body := `{"version":1,"records":[{"id":"cursor:composer-a","provider":"cursor","native_id":"composer-a","artifact_path":"cursor://root/composer/composer-a"}],"stamps":{"cursor://root/composer/composer-a":{"size":3,"mtime":"2026-01-01T00:00:00Z"}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	cache, _, err := readLegacyCache(t.Context(), path)
	if err == nil || len(cache.records) != 0 || len(cache.stamps) != 0 {
		t.Fatalf(
			"unsupported cache returned records=%v stamps=%v err=%v",
			cache.records,
			cache.stamps,
			err,
		)
	}
}
