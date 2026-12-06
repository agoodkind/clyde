package cursorstore

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestDecodeBubbleJSONReadsErrorDetailsRequestID(t *testing.T) {
	t.Parallel()

	requestID := "93228f25-6b61-4ca2-9c38-e07e28ce7318"
	payload := []byte(
		`{"_v":3,"type":2,"bubbleId":"err-1","requestId":"","errorDetails":{"requestId":"` + requestID + `","message":"rate limit"}}`,
	)

	bubble, err := DecodeBubbleJSON(payload)
	if err != nil {
		t.Fatalf("DecodeBubbleJSON returned error: %v", err)
	}

	if bubble.RequestID != requestID {
		t.Fatalf("RequestID = %q, want %q", bubble.RequestID, requestID)
	}

	topLevel := "11111111-6b61-4ca2-9c38-e07e28ce7318"
	bothPayload := []byte(
		`{"_v":3,"type":2,"bubbleId":"err-2","requestId":"` + topLevel + `","errorDetails":{"requestId":"` + requestID + `"}}`,
	)

	bothBubble, err := DecodeBubbleJSON(bothPayload)
	if err != nil {
		t.Fatalf("DecodeBubbleJSON with both ids returned error: %v", err)
	}

	if bothBubble.RequestID != topLevel {
		t.Fatalf("top-level RequestID = %q, want %q", bothBubble.RequestID, topLevel)
	}
}

func TestFindBubbleRequestIDInComposerMatchesErrorDetailsRequestID(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "state.vscdb")
	db, err := sql.Open("sqlite3", "file:"+dbPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	composerID := "a1c1b004-e8ed-40fe-ba21-b9fe049b32fb"
	requestID := "93228f25-6b61-4ca2-9c38-e07e28ce7318"
	bubbleKeyStr := bubbleKey(composerID, "7ed528b0-3534-4bc3-b216-5baa6183a324")
	bubbleVal := `{"_v":3,"type":2,"bubbleId":"7ed528b0-3534-4bc3-b216-5baa6183a324","requestId":"","errorDetails":{"requestId":"` + requestID + `"}}`

	for _, statement := range []string{
		"CREATE TABLE cursorDiskKV(key TEXT UNIQUE, value BLOB)",
		`INSERT INTO cursorDiskKV(key, value) VALUES ('` + bubbleKeyStr + `', '` + bubbleVal + `')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("exec %q: %v", statement, err)
		}
	}

	search, err := FindBubbleRequestIDInComposer(context.Background(), db, composerID, requestID)
	if err != nil {
		t.Fatalf("FindBubbleRequestIDInComposer returned error: %v", err)
	}

	if len(search.Carriers) != 1 || search.Carriers[0].ComposerID != composerID {
		t.Fatalf("Carriers = %+v, want single match for %q", search.Carriers, composerID)
	}

	if search.UnreadableRows != 0 {
		t.Fatalf("UnreadableRows = %d, want 0", search.UnreadableRows)
	}

	fullScan, err := ScanAllBubblesForRequestID(context.Background(), db, requestID)
	if err != nil {
		t.Fatalf("ScanAllBubblesForRequestID returned error: %v", err)
	}

	if len(fullScan.Carriers) != 1 || fullScan.Carriers[0].ComposerID != composerID {
		t.Fatalf("fullScan.Carriers = %+v, want single match for %q", fullScan.Carriers, composerID)
	}
}
