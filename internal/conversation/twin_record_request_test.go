package conversation

import (
	"context"
	"testing"
)

// TestResolveRequestTreatsTwinRecordsOfOneConversationAsSingleCarrier verifies
// that twin artifact records sharing one conversation id and one latest request
// id resolve as one conversation instead of reporting ambiguity.
func TestResolveRequestTreatsTwinRecordsOfOneConversationAsSingleCarrier(t *testing.T) {
	t.Parallel()

	requestID := "0e3f0000-0000-4000-8000-000000000001"
	topLevel := testRecord("cursor:twin-chat", ProviderCursor, "twin-chat", "twin chat")
	topLevel.ArtifactPath = "/tmp/agent-transcripts/twin-chat/twin-chat.jsonl"
	topLevel.LatestRequestID = requestID

	nested := testRecord("cursor:twin-chat", ProviderCursor, "twin-chat", "twin chat")
	nested.ArtifactPath = "/tmp/agent-transcripts/parent/subagents/twin-chat.jsonl"
	nested.LatestRequestID = requestID

	idx := testIndex(
		t,
		func(context.Context, *Registry, scanCache) (scanResult, error) {
			return scanResult{records: []Record{topLevel, nested}, stamps: nil}, nil
		},
	)

	resolution, err := idx.ResolveRequest(
		context.Background(),
		requestID,
		RequestLookupOptions{AllowFullScan: false},
	)
	if err != nil {
		t.Fatalf("ResolveRequest returned error: %v", err)
	}

	if !resolution.Found ||
		resolution.Origin != RequestOriginIndex ||
		resolution.Record.ID != "cursor:twin-chat" {
		t.Fatalf("resolution = %+v, want index hit for cursor:twin-chat", resolution)
	}

	resolved, err := idx.Resolve(context.Background(), requestID)
	if err != nil {
		t.Fatalf("Resolve returned error: %v", err)
	}

	if resolved.ID != "cursor:twin-chat" {
		t.Fatalf("resolved id = %q, want cursor:twin-chat", resolved.ID)
	}
}
