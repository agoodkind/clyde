package parser

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"goodkind.io/clyde/internal/conversation"
)

func writeGrokMetadata(t *testing.T, sessions string, id string, body string, changed time.Time) {
	t.Helper()

	dir := filepath.Join(sessions, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create session directory: %v", err)
	}

	path := filepath.Join(dir, grokSessionMetadataFile)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write session metadata: %v", err)
	}

	if err := os.Chtimes(path, changed, changed); err != nil {
		t.Fatalf("set session metadata time: %v", err)
	}

	database := filepath.Join(dir, grokSessionDatabase)
	if err := os.WriteFile(database, []byte("database"), 0o600); err != nil {
		t.Fatalf("write session database: %v", err)
	}

	if err := os.Chtimes(database, changed, changed); err != nil {
		t.Fatalf("set session database time: %v", err)
	}
}

func grokMetadataJSON(id string, title string) string {
	return fmt.Sprintf(
		`{"sessionId":%q,"title":%q,"workspacePaths":["/repo"],"updatedAtMs":1800000000000}`,
		id,
		title,
	)
}

func TestDiscoverDecodesGrokMetadataAgainOnlyAfterAChange(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", "")
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", "")

	sessions := filepath.Join(home, ".grok", "agent-host-daemon", "sessions")
	changed := time.Date(2026, time.May, 2, 12, 0, 0, 0, time.UTC)
	writeGrokMetadata(t, sessions, "session-a", grokMetadataJSON("session-a", "Alpha"), changed)
	writeGrokMetadata(t, sessions, "session-b", grokMetadataJSON("session-b", "Bravo"), changed)
	writeGrokMetadata(t, sessions, "session-broken", `{"sessionId":`, changed)

	reads := 0
	parser := New()
	parser.readGrokMetadata = func(path string) ([]byte, error) {
		reads++

		return os.ReadFile(path)
	}

	discover := func(parser *Parser) ([]conversation.ScanCandidate, []conversation.Record) {
		t.Helper()

		candidates, err := parser.Discover(t.Context(), nil)
		if err != nil {
			t.Fatalf("Discover returned error: %v", err)
		}

		records := make([]conversation.Record, 0, len(candidates))

		for _, candidate := range candidates {
			record, ok := parser.ScanRecord(candidate.Path, candidate.Stamp)
			if !ok {
				t.Fatalf("ScanRecord(%q) returned ok=false", candidate.Path)
			}

			records = append(records, record)
		}

		return candidates, records
	}

	assertDiscovery := func(step string, wantReads int, wantRecords int) {
		t.Helper()

		reads = 0
		candidates, records := discover(parser)
		if reads != wantReads {
			t.Fatalf("%s: metadata reads = %d, want %d", step, reads, wantReads)
		}

		if len(records) != wantRecords {
			t.Fatalf("%s: records = %d, want %d", step, len(records), wantRecords)
		}

		freshCandidates, freshRecords := discover(New())
		if !reflect.DeepEqual(candidates, freshCandidates) ||
			!reflect.DeepEqual(records, freshRecords) {
			t.Fatalf("%s: records = %+v, want %+v of a new parser", step, records, freshRecords)
		}

		if len(parser.grokMetadataFiles) != wantRecords {
			t.Fatalf(
				"%s: stored metadata files = %d, want %d",
				step,
				len(parser.grokMetadataFiles),
				wantRecords,
			)
		}
	}

	assertDiscovery("first", 3, 2)
	// Each pass reads the broken file again and reports the failure again.
	assertDiscovery("unchanged", 1, 2)

	writeGrokMetadata(
		t,
		sessions,
		"session-b",
		grokMetadataJSON("session-b", "Delta"),
		changed.Add(time.Second),
	)
	assertDiscovery("equal length with a new time", 2, 2)

	writeGrokMetadata(t, sessions, "session-a", grokMetadataJSON("session-a", "Longer"), changed)
	assertDiscovery("new length with an equal time", 2, 2)

	if err := os.RemoveAll(filepath.Join(sessions, "session-a")); err != nil {
		t.Fatalf("remove session: %v", err)
	}

	assertDiscovery("removed session", 1, 1)

	if err := os.RemoveAll(sessions); err != nil {
		t.Fatalf("remove sessions root: %v", err)
	}

	assertDiscovery("removed root", 0, 0)
}
