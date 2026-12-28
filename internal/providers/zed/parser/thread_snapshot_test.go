package parser

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/conversation"
	zedstore "goodkind.io/clyde/internal/providers/zed/store"
	"goodkind.io/clyde/internal/transcript"
)

const parseFailureEvent = "providers.zed.parser.discover_parse_thread_payload_failed"

// zedWork counts the database reads and payload decodes of one parser.
type zedWork struct {
	reads   int
	decodes int
}

func newCountingParser(work *zedWork) *Parser {
	parser := New()
	parser.readThreadRows = func(
		ctx context.Context,
		root zedstore.DataRoot,
	) ([]zedstore.ThreadRow, bool) {
		work.reads++

		return readThreadRowsForRoot(ctx, root)
	}
	parser.parseThread = func(
		dataType zedstore.DataType,
		data []byte,
	) (zedstore.ThreadDocument, error) {
		work.decodes++

		return zedstore.ParseThreadDocument(dataType, data)
	}

	return parser
}

// zedDiscovery is everything a caller can observe after one Discover.
type zedDiscovery struct {
	Candidates []conversation.ScanCandidate
	Records    []conversation.Record
	Messages   [][]transcript.Message
}

func discoverAll(t *testing.T, parser *Parser) zedDiscovery {
	t.Helper()

	candidates, err := parser.Discover(t.Context(), nil)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	result := zedDiscovery{Candidates: candidates, Records: nil, Messages: nil}

	for _, candidate := range candidates {
		record, ok := parser.ScanRecord(candidate.Path, candidate.Stamp)
		if !ok {
			t.Fatalf("ScanRecord(%q) returned ok=false", candidate.Path)
		}

		messages, err := conversation.CollectMessages(
			parser.Stream(
				candidate.Path,
				conversation.LoadOptions{IncludeSystemMessages: true, IncludeToolOutputs: true},
			),
		)
		if err != nil {
			t.Fatalf("collect messages of %q: %v", candidate.Path, err)
		}

		result.Records = append(result.Records, record)
		result.Messages = append(result.Messages, messages)
	}

	return result
}

func assertDiscoverWork(t *testing.T, parser *Parser, work *zedWork, want zedWork) zedDiscovery {
	t.Helper()

	*work = zedWork{reads: 0, decodes: 0}
	got := discoverAll(t, parser)
	if *work != want {
		t.Fatalf("Discover work = %+v, want %+v", *work, want)
	}

	if fresh := discoverAll(t, New()); !reflect.DeepEqual(got, fresh) {
		t.Fatalf("reused discovery = %+v, want the result of a new parser %+v", got, fresh)
	}

	return got
}

func zedMessageJSON(text string) []byte {
	return fmt.Appendf(
		nil,
		`{"version":"0.3.0","title":"Thread","updated_at":"2026-06-27T12:00:00Z",`+
			`"messages":[{"User":{"id":"user-1","content":[{"Text":%q}]}}]}`,
		text,
	)
}

func TestDiscoverReadsZedThreadsAgainOnlyAfterAChange(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLYDE_ZED_DATA_DIRS", root)
	updatedAt := time.Date(2026, time.June, 27, 12, 0, 0, 0, time.UTC)
	sidebarPath := filepath.Join(root, "db", "0-stable", "db.sqlite")

	for _, threadID := range []string{"thread-a", "thread-b", "thread-late"} {
		writeThreadsRow(t, root, threadID, "", updatedAt, zedMessageJSON("text of "+threadID))
	}

	writeSidebarRow(t, sidebarPath, "thread-a", "", "A", "", updatedAt)
	writeSidebarRow(t, sidebarPath, "thread-b", "", "B", "", updatedAt)

	var work zedWork
	parser := newCountingParser(&work)

	assertDiscoverWork(t, parser, &work, zedWork{reads: 1, decodes: 2})
	assertDiscoverWork(t, parser, &work, zedWork{reads: 0, decodes: 0})

	// The first two passes did not decode thread-late.
	writeSidebarRow(t, sidebarPath, "thread-late", "", "Late", "", updatedAt)
	late := assertDiscoverWork(t, parser, &work, zedWork{reads: 0, decodes: 1})
	if len(late.Candidates) != 3 {
		t.Fatalf("candidates = %d, want 3 after the new metadata", len(late.Candidates))
	}

	execThreads(
		t,
		root,
		`UPDATE threads SET data = ?, updated_at = ? WHERE id = 'thread-b'`,
		zedMessageJSON("changed text"),
		updatedAt.Add(time.Hour).Format(time.RFC3339),
	)
	assertDiscoverWork(t, parser, &work, zedWork{reads: 1, decodes: 1})

	execThreads(t, root, `DELETE FROM threads WHERE id = 'thread-a'`)
	remaining := assertDiscoverWork(t, parser, &work, zedWork{reads: 1, decodes: 0})
	if len(remaining.Candidates) != 2 {
		t.Fatalf("candidates = %d, want 2 after the delete", len(remaining.Candidates))
	}

	logPath := filepath.Join(root, "threads", "threads.db-wal")
	if err := os.WriteFile(logPath, []byte("log"), 0o600); err != nil {
		t.Fatalf("write database log: %v", err)
	}

	assertDiscoverWork(t, parser, &work, zedWork{reads: 1, decodes: 0})

	changed := updatedAt.Add(2 * time.Hour)
	if err := os.Chtimes(logPath, changed, changed); err != nil {
		t.Fatalf("change database log time: %v", err)
	}

	assertDiscoverWork(t, parser, &work, zedWork{reads: 1, decodes: 0})
	assertDiscoverWork(t, parser, &work, zedWork{reads: 0, decodes: 0})
}

func TestDiscoverReportsAnUnreadableZedThreadOnEveryPass(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLYDE_ZED_DATA_DIRS", root)
	updatedAt := time.Date(2026, time.June, 27, 12, 0, 0, 0, time.UTC)
	writeThreadsRow(t, root, "broken", "", updatedAt, []byte(`{"version":`))
	writeSidebarRow(
		t,
		filepath.Join(root, "db", "0-stable", "db.sqlite"),
		"broken",
		"",
		"Broken",
		"",
		updatedAt,
	)

	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	var work zedWork
	parser := newCountingParser(&work)

	for pass := range 3 {
		logged.Reset()
		candidates, err := parser.Discover(t.Context(), nil)
		if err != nil {
			t.Fatalf("Discover pass %d returned error: %v", pass, err)
		}

		if len(candidates) != 0 {
			t.Fatalf("Discover pass %d returned %d candidates, want 0", pass, len(candidates))
		}

		if count := strings.Count(logged.String(), parseFailureEvent); count != 1 {
			t.Fatalf("Discover pass %d logged the failure %d times, want 1", pass, count)
		}
	}

	if work.decodes != 1 {
		t.Fatalf("decodes = %d, want 1 for an unchanged payload", work.decodes)
	}

	execThreads(t, root, `UPDATE threads SET data = ?`, zedMessageJSON("repaired"))
	assertDiscoverWork(t, parser, &work, zedWork{reads: 1, decodes: 1})
}

func execThreads(t *testing.T, root string, statement string, arguments ...any) {
	t.Helper()

	db, err := sql.Open("sqlite3", "file:"+filepath.Join(root, "threads", "threads.db"))
	if err != nil {
		t.Fatalf("open threads database: %v", err)
	}

	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), statement, arguments...); err != nil {
		t.Fatalf("change threads database: %v", err)
	}
}
