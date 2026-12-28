package conversation

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

// TestUnreadableCacheKeepsObservedRequests starts the worker with a truncated
// cache and a complete request history. Earlier versions replaced the history
// with the current requests of the scan.
func TestUnreadableCacheKeepsObservedRequests(t *testing.T) {
	const (
		oldRequest    = "2fd243b2-5b7f-4ebf-81f2-efa8d6fd095f"
		latestRequest = "13bcb000-6ab4-4774-942b-232bfd653d4c"
		conversation  = "cursor:one"
	)

	record := testRecord(conversation, ProviderCursor, "one", "chat")
	record.LatestRequestID = latestRequest

	idx := testIndex(
		t,
		func(context.Context, *Registry, scanCache) (scanResult, error) {
			return scanResult{changed: true, records: []Record{record}}, nil
		},
	)
	idx.debounce = 0

	for path, body := range map[string]string{
		filepath.Join(
			filepath.Dir(idx.cachePath),
			"conversation-index.json",
		): `{"version":5,"records":[{`,
		filepath.Join(
			filepath.Dir(idx.retainedPath),
			"observed-requests.json",
		): `{"version":1,"entries":[{"request_id":"` +
			oldRequest + `","conversation_ids":["` + conversation + `"]}]}`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	synctest.Test(
		t,
		func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				idx.Start(ctx, time.Hour)
			}()
			time.Sleep(time.Minute)
			cancel()
			<-done
		},
	)

	restarted := testIndex(t, idx.scanProvider)
	restarted.cachePath, restarted.retainedPath = idx.cachePath, idx.retainedPath

	for _, current := range []*Index{idx, restarted} {
		for _, requestID := range []string{oldRequest, latestRequest} {
			resolution, err := current.ResolveRequest(
				t.Context(),
				requestID,
				RequestLookupOptions{AllowFullScan: false},
			)
			if err != nil || resolution.Record.ID != conversation {
				t.Fatalf("request %s = %+v, err %v", requestID, resolution, err)
			}
		}
	}
}
