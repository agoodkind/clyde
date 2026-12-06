package conversation

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestResolveRequestRetainsOverwrittenLatestRequestIDAcrossRefreshAndRestart(t *testing.T) {
	t.Parallel()

	firstRequestID := "174a2844-95e6-4172-8124-8dee93c58b48"
	secondRequestID := "2fd243b2-5b7f-4ebf-81f2-efa8d6fd095f"
	chatID := "cursor:a1c1b004-e8ed-40fe-ba21-b9fe049b32fb"
	nativeID := "a1c1b004-e8ed-40fe-ba21-b9fe049b32fb"

	currentRequestID := firstRequestID
	scanFn := func(context.Context, *Registry, scanCache) (scanResult, error) {
		record := testRecord(chatID, ProviderCursor, nativeID, "Auto apply work status")
		record.LatestRequestID = currentRequestID

		return scanResult{changed: true, records: []Record{record}, stamps: nil}, nil
	}

	idx := testIndex(t, scanFn)
	if err := idx.Refresh(context.Background()); err != nil {
		t.Fatalf("first Refresh returned error: %v", err)
	}

	// A newer turn overwrites LatestRequestID on the same conversation.
	currentRequestID = secondRequestID
	if err := idx.Refresh(context.Background()); err != nil {
		t.Fatalf("second Refresh returned error: %v", err)
	}

	firstResolution, err := idx.ResolveRequest(
		context.Background(),
		firstRequestID,
		RequestLookupOptions{AllowFullScan: false},
	)
	if err != nil {
		t.Fatalf("ResolveRequest(firstRequestID) returned error: %v", err)
	}

	if !firstResolution.Found ||
		firstResolution.Origin != RequestOriginIndex ||
		firstResolution.Record.ID != chatID {
		t.Fatalf("first resolution = %+v, want index hit for %q", firstResolution, chatID)
	}

	// Simulate a daemon restart after a cache wipe while durable state remains.
	if err := os.Remove(idx.cachePath); err != nil {
		t.Fatalf("remove cache file: %v", err)
	}

	restarted := testIndex(t, scanFn)
	restarted.cachePath = idx.cachePath
	restarted.retainedPath = idx.retainedPath

	if err := restarted.Refresh(context.Background()); err != nil {
		t.Fatalf("restarted Refresh returned error: %v", err)
	}

	afterRestart, err := restarted.ResolveRequest(
		context.Background(),
		firstRequestID,
		RequestLookupOptions{AllowFullScan: false},
	)
	if err != nil {
		t.Fatalf("restarted ResolveRequest returned error: %v", err)
	}

	if !afterRestart.Found ||
		afterRestart.Origin != RequestOriginIndex ||
		afterRestart.Record.ID != chatID {
		t.Fatalf("after-restart resolution = %+v, want index hit for %q", afterRestart, chatID)
	}

	resolved, err := restarted.Resolve(context.Background(), firstRequestID)
	if err != nil {
		t.Fatalf("restarted Resolve returned error: %v", err)
	}

	if resolved.ID != chatID {
		t.Fatalf("restarted Resolve ID = %q, want %q", resolved.ID, chatID)
	}
}

func TestResolveRequestPersistsLiveHitIntoObservedHistory(t *testing.T) {
	t.Parallel()

	requestID := "13bcb000-6ab4-4774-942b-232bfd653d4c"
	chatID := "cursor:267bbb56-4cd4-4584-bd53-b1241c08d062"
	nativeID := "267bbb56-4cd4-4584-bd53-b1241c08d062"

	var lookups atomic.Int64
	resolver := stubParser{
		provider: ProviderCursor,
		match: RequestMatch{
			Found:                true,
			Provider:             ProviderCursor,
			NativeConversationID: nativeID,
			Origin:               RequestOriginLive,
			Reason:               RequestNotFoundReasonUnspecified,
		},
		err:     nil,
		lookups: &lookups,
	}

	scanFn := func(context.Context, *Registry, scanCache) (scanResult, error) {
		record := testRecord(chatID, ProviderCursor, nativeID, "chat")

		return scanResult{changed: true, records: []Record{record}, stamps: nil}, nil
	}

	idx := testIndex(t, scanFn, resolver)
	if err := idx.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh returned error: %v", err)
	}

	first, err := idx.ResolveRequest(
		context.Background(),
		requestID,
		RequestLookupOptions{AllowFullScan: false},
	)
	if err != nil {
		t.Fatalf("first ResolveRequest returned error: %v", err)
	}

	if !first.Found || first.Origin != RequestOriginLive || first.Record.ID != chatID {
		t.Fatalf("first resolution = %+v, want live hit for %q", first, chatID)
	}

	if got := lookups.Load(); got != 1 {
		t.Fatalf("first lookup count = %d, want 1", got)
	}

	// Second lookup answers from the durable observed request history without
	// asking the provider resolver again.
	second, err := idx.ResolveRequest(
		context.Background(),
		requestID,
		RequestLookupOptions{AllowFullScan: false},
	)
	if err != nil {
		t.Fatalf("second ResolveRequest returned error: %v", err)
	}

	if !second.Found || second.Origin != RequestOriginIndex || second.Record.ID != chatID {
		t.Fatalf("second resolution = %+v, want index hit for %q", second, chatID)
	}

	if got := lookups.Load(); got != 1 {
		t.Fatalf("second lookup count = %d, want 1", got)
	}
}

func TestObservedRequestHistoryReportsAmbiguityAcrossDistinctConversations(t *testing.T) {
	t.Parallel()

	sharedRequestID := "99999999-95e6-4172-8124-8dee93c58b48"
	originalID := "cursor:orig"
	duplicateID := "cursor:dup"

	step := 1
	scanFn := func(context.Context, *Registry, scanCache) (scanResult, error) {
		orig := testRecord(originalID, ProviderCursor, "orig", "chat")
		dup := testRecord(duplicateID, ProviderCursor, "dup", "(1) chat")
		if step == 1 {
			orig.LatestRequestID = sharedRequestID

			return scanResult{changed: true, records: []Record{orig}, stamps: nil}, nil
		}

		orig.LatestRequestID = "aaaaaaaa-95e6-4172-8124-8dee93c58b48"
		dup.LatestRequestID = sharedRequestID

		return scanResult{changed: true, records: []Record{orig, dup}, stamps: nil}, nil
	}

	idx := testIndex(t, scanFn)
	if err := idx.Refresh(context.Background()); err != nil {
		t.Fatalf("step 1 Refresh returned error: %v", err)
	}

	step = 2
	if err := idx.Refresh(context.Background()); err != nil {
		t.Fatalf("step 2 Refresh returned error: %v", err)
	}

	resolution, err := idx.ResolveRequest(
		context.Background(),
		sharedRequestID,
		RequestLookupOptions{AllowFullScan: false},
	)
	if err != nil {
		t.Fatalf("ResolveRequest returned error: %v", err)
	}

	if resolution.Found || resolution.Reason != RequestNotFoundReasonAmbiguousConversation {
		t.Fatalf("resolution = %+v, want ambiguous_conversation", resolution)
	}
}

func TestReadObservedRequestsRejectsUnsupportedVersion(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), observedRequestsFilename)
	if err := os.WriteFile(path, []byte(`{"version":999,"entries":[]}`), 0o600); err != nil {
		t.Fatalf("write invalid version file: %v", err)
	}

	if _, err := readObservedRequests(path); err == nil {
		t.Fatal("readObservedRequests accepted unsupported version, want error")
	}
}
