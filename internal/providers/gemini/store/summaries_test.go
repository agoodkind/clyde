package geministore

import (
	"context"
	"database/sql"
	_ "embed"
	"os"
	"path/filepath"
	"testing"
)

//go:embed testdata_summaries_test.sql
var testSummariesSchemaSQL string

func TestOpenReadOnlyDatabaseReadsWALAndLeavesNoLockFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "conversation_summaries.db")
	writer, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open writer db: %v", err)
	}

	if _, err := writer.ExecContext(context.Background(), testSummariesSchemaSQL); err != nil {
		_ = writer.Close()
		t.Fatalf("seed summaries db: %v", err)
	}

	// Keep the writer open so uncheckpointed WAL frames remain on disk.
	summaries, err := ReadConversationSummaries(context.Background(), dbPath)
	if err != nil {
		_ = writer.Close()
		t.Fatalf("ReadConversationSummaries() with active WAL err = %v", err)
	}

	if len(summaries) != 2 {
		_ = writer.Close()
		t.Fatalf("len(summaries) = %d, want 2", len(summaries))
	}

	if !summaries["conv-1"].Archived {
		_ = writer.Close()
		t.Fatal("summaries[conv-1].Archived = false, want true")
	}

	if summaries["conv-sub"].ParentConversationID != "conv-1" ||
		summaries["conv-sub"].AgentName != "research" {
		_ = writer.Close()
		t.Fatalf("subagent summary = %#v", summaries["conv-sub"])
	}

	if err := writer.Close(); err != nil {
		t.Fatalf("close writer db: %v", err)
	}

	// Remove WAL/SHM after clean close and verify immutable read creates no -shm.
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")

	closedSummaries, err := ReadConversationSummaries(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("ReadConversationSummaries() on closed db err = %v", err)
	}

	if len(closedSummaries) != 2 {
		t.Fatalf("closed len(summaries) = %d, want 2", len(closedSummaries))
	}

	if _, statErr := os.Stat(dbPath + "-shm"); !os.IsNotExist(statErr) {
		t.Fatalf("expected no -shm file after immutable read, stat err = %v", statErr)
	}
}
