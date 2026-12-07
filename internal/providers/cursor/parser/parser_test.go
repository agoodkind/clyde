package parser

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/providerid"
	cursorstore "goodkind.io/clyde/internal/providers/cursor/store"
)

const (
	sharedConversationID    = "11111111-1111-4111-8111-111111111111"
	jsonlOnlyConversationID = "22222222-2222-4222-8222-222222222222"
	composerOnlyID          = "33333333-3333-4333-8333-333333333333"
)

var _ conversation.Parser = (*Parser)(nil)

func TestParserDiscoversScansAndStreamsCursorSources(t *testing.T) {
	rootDir := t.TempDir()
	projectsDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", projectsDir)

	projectKey := "Users-alice-source-cursor-repo"
	sharedJSONLPath := writeCursorJSONLTranscript(
		t,
		projectsDir,
		projectKey,
		sharedConversationID,
		[]string{
			`{"role":"user","message":{"content":[{"type":"text","text":"jsonl title"}]}}`,
			`{"role":"assistant","message":{"content":[{"type":"text","text":"jsonl answer"},{"type":"tool_use","name":"read_file","input":{"path":"main.go"}}]}}`,
		},
	)
	jsonlOnlyPath := writeCursorJSONLTranscript(
		t,
		projectsDir,
		projectKey,
		jsonlOnlyConversationID,
		[]string{
			`{"role":"user","message":{"content":[{"type":"text","text":"jsonl only title"}]}}`,
		},
	)

	globalDBPath := filepath.Join(rootDir, "globalStorage", "state.vscdb")
	createCursorParserGlobalDB(t, globalDBPath)
	createCursorParserWorkspaceDB(t, rootDir, "workspace-hash")

	parser := New()
	candidates, err := parser.Discover(context.Background(), nil)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	if len(candidates) != 4 {
		t.Fatalf("Discover returned %d candidates, want 4: %#v", len(candidates), candidates)
	}

	if !slices.IsSortedFunc(
		candidates,
		func(left conversation.ScanCandidate, right conversation.ScanCandidate) int {
			return strings.Compare(left.Path, right.Path)
		},
	) {
		t.Fatalf("candidates are not sorted by path: %#v", candidates)
	}

	paths := candidatePaths(candidates)
	if !slices.Contains(paths, sharedJSONLPath) {
		t.Fatalf("shared JSONL path missing from candidates: %#v", paths)
	}

	if !slices.Contains(paths, jsonlOnlyPath) {
		t.Fatalf("jsonl-only path missing from candidates: %#v", paths)
	}

	if slices.ContainsFunc(
		paths,
		func(path string) bool {
			return strings.HasPrefix(
				path,
				"cursor://",
			) && strings.Contains(path, sharedConversationID)
		},
	) {
		t.Fatalf("shared composer was not deduped in favor of JSONL: %#v", paths)
	}

	recordsByPath := make(map[string]conversation.Record)

	for _, candidate := range candidates {
		record, ok := parser.ScanRecord(candidate.Path, candidate.Stamp)
		if !ok {
			t.Fatalf("ScanRecord(%q) ok = false, want true", candidate.Path)
		}

		recordsByPath[candidate.Path] = record
	}

	sharedRecord := recordsByPath[sharedJSONLPath]
	if sharedRecord.ID != conversation.DerivedID(
		providerid.ProviderCursor,
		sharedConversationID,
		sharedJSONLPath,
	) {
		t.Fatalf("shared ID = %q", sharedRecord.ID)
	}

	if sharedRecord.Title != "jsonl title" {
		t.Fatalf("shared Title = %q, want jsonl title", sharedRecord.Title)
	}

	if sharedRecord.ArtifactKind != "cursor_agent_transcript" {
		t.Fatalf("shared ArtifactKind = %q", sharedRecord.ArtifactKind)
	}

	composerPath := findPathContaining(t, paths, composerOnlyID)
	composerRecord := recordsByPath[composerPath]
	if composerRecord.NativeID != composerOnlyID {
		t.Fatalf("composer NativeID = %q", composerRecord.NativeID)
	}

	if composerRecord.Title != "Composer Workspace Title" {
		t.Fatalf("composer Title = %q, want workspace title", composerRecord.Title)
	}

	if composerRecord.WorkspaceRoot != filepath.FromSlash("/Users/alice/source/cursor repo") {
		t.Fatalf("composer WorkspaceRoot = %q", composerRecord.WorkspaceRoot)
	}

	if composerRecord.ArtifactKind != "cursor_background_composer" {
		t.Fatalf("composer ArtifactKind = %q", composerRecord.ArtifactKind)
	}

	if !composerRecord.Archived {
		t.Fatal("composer Archived = false, want true")
	}

	legacyPath := findPathContaining(t, paths, legacyID("workspace-hash", "tab-a"))
	legacyRecord := recordsByPath[legacyPath]
	if legacyRecord.NativeID != legacyID("workspace-hash", "tab-a") {
		t.Fatalf(
			"legacy NativeID = %q, want %q",
			legacyRecord.NativeID,
			legacyID("workspace-hash", "tab-a"),
		)
	}

	if legacyRecord.Title != "Legacy Title" {
		t.Fatalf("legacy Title = %q, want Legacy Title", legacyRecord.Title)
	}

	if legacyRecord.ArtifactKind != "cursor_legacy_chat" {
		t.Fatalf("legacy ArtifactKind = %q", legacyRecord.ArtifactKind)
	}

	repeated, err := parser.Discover(context.Background(), recordsByPath)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.EqualFunc(
		candidates,
		repeated,
		func(left, right conversation.ScanCandidate) bool {
			return left.Path == right.Path && left.Selector == right.Selector &&
				left.Stamp.Equal(right.Stamp)
		},
	) {
		t.Fatalf("unchanged discovery changed candidates: %#v", repeated)
	}

	jsonlMessages, err := conversation.CollectMessages(
		parser.Stream(
			sharedJSONLPath,
			conversation.LoadOptions{
				IncludeSystemPrompts:  false,
				IncludeSystemMessages: false,
				IncludeToolOutputs:    false,
			},
		),
	)
	if err != nil {
		t.Fatalf("CollectMessages JSONL returned error: %v", err)
	}

	if len(jsonlMessages) != 2 {
		t.Fatalf("jsonl messages len = %d, want 2", len(jsonlMessages))
	}

	if jsonlMessages[1].Text != "jsonl answer" {
		t.Fatalf("jsonl assistant text = %q", jsonlMessages[1].Text)
	}

	if len(jsonlMessages[1].Tools) != 1 || jsonlMessages[1].Tools[0].Name != "read_file" {
		t.Fatalf("jsonl assistant tools = %#v", jsonlMessages[1].Tools)
	}

	composerMessages, err := conversation.CollectMessages(
		parser.Stream(
			composerPath,
			conversation.LoadOptions{
				IncludeSystemPrompts:  false,
				IncludeSystemMessages: false,
				IncludeToolOutputs:    true,
			},
		),
	)
	if err != nil {
		t.Fatalf("CollectMessages composer returned error: %v", err)
	}

	if len(composerMessages) != 2 {
		t.Fatalf("composer messages len = %d, want 2", len(composerMessages))
	}

	if composerMessages[0].Role != "user" || composerMessages[0].Text != "composer question" {
		t.Fatalf("first composer message = %#v", composerMessages[0])
	}

	if composerMessages[1].Thinking != "composer thought" {
		t.Fatalf("composer thinking = %q", composerMessages[1].Thinking)
	}

	if len(composerMessages[1].Tools) != 1 || composerMessages[1].Tools[0].Output != "tool output" {
		t.Fatalf("composer tools = %#v", composerMessages[1].Tools)
	}

	legacyMessages, err := conversation.CollectMessages(
		parser.Stream(
			legacyPath,
			conversation.LoadOptions{
				IncludeSystemPrompts:  false,
				IncludeSystemMessages: false,
				IncludeToolOutputs:    false,
			},
		),
	)
	if err != nil {
		t.Fatalf("CollectMessages legacy returned error: %v", err)
	}

	if len(legacyMessages) != 2 {
		t.Fatalf("legacy messages len = %d, want 2", len(legacyMessages))
	}

	if legacyMessages[0].Role != "user" || legacyMessages[1].Role != "assistant" {
		t.Fatalf("legacy roles = %#v", legacyMessages)
	}
}

// TestParserAdmitsComposersByWhatTheyStoreNotByTheirHeaderList covers the three
// shapes a chat's header reference list and its key range can combine into.
//
// The list alone cannot decide the empty case, because it is not a complete index
// of a chat's bubbles. Measured on a real store, 631 of 2,470 chats list no
// references, 9 of those hold stored bubbles anyway, and one is a 2,189-message
// agent run that did not appear in `conversation list` when the list used the header alone.
// The other 622 hold no bubble row at all and stay out.
func TestParserAdmitsComposersByWhatTheyStoreNotByTheirHeaderList(t *testing.T) {
	rootDir := t.TempDir()
	projectsDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", projectsDir)

	globalDBPath := filepath.Join(rootDir, "globalStorage", "state.vscdb")
	if err := os.MkdirAll(filepath.Dir(globalDBPath), 0o755); err != nil {
		t.Fatalf("MkdirAll global db dir: %v", err)
	}

	db, err := sql.Open("sqlite3", "file:"+globalDBPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("sql.Open global db: %v", err)
	}

	draftComposerID := "44444444-4444-4444-8444-444444444444"
	realComposerID := "55555555-5555-4555-8555-555555555555"
	unlistedComposerID := "66666666-6666-4666-8666-666666666666"

	statements := []string{
		"CREATE TABLE ItemTable(key TEXT UNIQUE, value BLOB)",
		"CREATE TABLE cursorDiskKV(key TEXT UNIQUE, value BLOB)",
		`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + draftComposerID + `', '{"composerId":"` + draftComposerID + `","name":"","createdAt":1710000000000,"lastUpdatedAt":1710000000100,"isDraft":true,"fullConversationHeadersOnly":[]}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + realComposerID + `', '{"composerId":"` + realComposerID + `","name":"Real","createdAt":1710000000200,"lastUpdatedAt":1710000000300,"fullConversationHeadersOnly":[{"bubbleId":"real-user","type":1}]}')`,
		// A chat Cursor left with no header references, no `lastUpdatedAt`, and a
		// stored conversation, which is the shape of the 2,189-message agent run.
		`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + unlistedComposerID + `', '{"composerId":"` + unlistedComposerID + `","name":"Unlisted","createdAt":1710000000400,"fullConversationHeadersOnly":[]}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:` + unlistedComposerID + `:u-1', '{"_v":3,"type":1,"bubbleId":"u-1","text":"the unlisted question","createdAt":"2026-05-06T05:00:00.000Z"}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:` + unlistedComposerID + `:u-2', '{"_v":3,"type":2,"bubbleId":"u-2","text":"the unlisted answer","createdAt":"2026-05-06T05:00:10.000Z"}')`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatalf("exec statement %q: %v", statement, err)
		}
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close global db: %v", err)
	}

	parser := New()
	candidates, err := parser.Discover(context.Background(), nil)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	paths := candidatePaths(candidates)
	if slices.ContainsFunc(
		paths,
		func(path string) bool {
			return strings.Contains(path, draftComposerID)
		},
	) {
		t.Fatalf("draft composer with nothing stored was offered as a candidate: %#v", paths)
	}

	if !slices.ContainsFunc(
		paths,
		func(path string) bool {
			return strings.Contains(path, realComposerID)
		},
	) {
		t.Fatalf("real composer missing from candidates: %#v", paths)
	}

	unlistedPath := findPathContaining(t, paths, unlistedComposerID)
	unlistedStamp := conversation.FileStamp{Size: 0, Mtime: time.Time{}}

	for _, candidate := range candidates {
		if candidate.Path == unlistedPath {
			unlistedStamp = candidate.Stamp
		}
	}

	if unlistedStamp.Size == 0 {
		t.Fatal("unlisted composer stamp has no bubble-range revision")
	}

	// The stamp is the change key rather than a byte count. This chat has no
	// `lastUpdatedAt` for the stamp's time to track. Only the change key moves when
	// the chat does. Retrying a turn is the case the revision alone
	// cannot catch: it gives the chat a new request id while the stored bubbles and
	// the time stay exactly as they were.
	issued := cursorstore.ComposerHeader{
		ComposerID:               unlistedComposerID,
		LastUpdatedAt:            0,
		LatestChatGenerationUUID: "11111111-aaaa-4aaa-8aaa-111111111111",
	}
	retried := issued
	retried.LatestChatGenerationUUID = "22222222-bbbb-4bbb-8bbb-222222222222"
	if composerChangeKey(7, issued) == composerChangeKey(7, retried) {
		t.Fatal(
			"the change key ignores the latest request id, so a retried turn leaves the record holding an id the chat no longer has",
		)
	}

	messages, err := conversation.CollectMessages(
		parser.Stream(
			unlistedPath,
			conversation.LoadOptions{
				IncludeSystemPrompts:  false,
				IncludeSystemMessages: false,
				IncludeToolOutputs:    false,
			},
		),
	)
	if err != nil {
		t.Fatalf("CollectMessages for the unlisted composer returned error: %v", err)
	}

	if len(messages) != 2 || messages[0].Text != "the unlisted question" ||
		messages[1].Text != "the unlisted answer" {
		t.Fatalf("unlisted composer messages = %#v, want both stored turns", messages)
	}
}

func candidatePaths(candidates []conversation.ScanCandidate) []string {
	paths := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		paths = append(paths, candidate.Path)
	}

	return paths
}

func findPathContaining(t *testing.T, paths []string, needle string) string {
	t.Helper()

	for _, path := range paths {
		if strings.Contains(path, needle) {
			return path
		}
	}

	t.Fatalf("no path contains %q in %#v", needle, paths)

	return ""
}

func writeCursorJSONLTranscript(
	t *testing.T,
	root string,
	projectKey string,
	conversationID string,
	lines []string,
) string {
	t.Helper()

	path := filepath.Join(
		root,
		projectKey,
		"agent-transcripts",
		conversationID,
		conversationID+".jsonl",
	)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll transcript dir: %v", err)
	}

	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile transcript: %v", err)
	}

	return path
}

func createCursorParserGlobalDB(t *testing.T, dbPath string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("MkdirAll global db dir: %v", err)
	}

	db, err := sql.Open("sqlite3", "file:"+dbPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("sql.Open global db: %v", err)
	}

	statements := []string{
		"CREATE TABLE ItemTable(key TEXT UNIQUE, value BLOB)",
		"CREATE TABLE cursorDiskKV(key TEXT UNIQUE, value BLOB)",
		`INSERT INTO ItemTable(key, value) VALUES ('backgroundComposer.windowBcMapping', '{"1":[{"bcId":"33333333-3333-4333-8333-333333333333"}]}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:11111111-1111-4111-8111-111111111111', '{"composerId":"11111111-1111-4111-8111-111111111111","name":"Shared Composer","createdAt":1710000000000,"lastUpdatedAt":1710000000100,"status":"none","unifiedMode":"agent","forceMode":"","fullConversationHeadersOnly":[{"bubbleId":"shared-user","type":1}]}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:33333333-3333-4333-8333-333333333333', '{"composerId":"33333333-3333-4333-8333-333333333333","name":"","createdAt":1710000000200,"lastUpdatedAt":1710000000300,"status":"none","unifiedMode":"agent","forceMode":"","fullConversationHeadersOnly":[{"bubbleId":"composer-user","type":1},{"bubbleId":"composer-assistant","type":2}]}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:33333333-3333-4333-8333-333333333333:composer-user', '{"_v":3,"type":1,"bubbleId":"composer-user","text":"composer question"}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:33333333-3333-4333-8333-333333333333:composer-assistant', '{"_v":3,"type":2,"bubbleId":"composer-assistant","text":"composer answer","thinking":{"text":"composer thought"},"toolFormerData":{"name":"read_file","rawArgs":"{\"path\":\"README.md\"}","result":"tool output","status":"success"}}')`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatalf("exec global statement %q: %v", statement, err)
		}
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close global db: %v", err)
	}
}

func createCursorParserWorkspaceDB(t *testing.T, rootDir string, workspaceHash string) {
	t.Helper()

	workspaceDir := filepath.Join(rootDir, "workspaceStorage", workspaceHash)
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		t.Fatalf("MkdirAll workspace dir: %v", err)
	}

	workspaceJSONPath := filepath.Join(workspaceDir, "workspace.json")
	if err := os.WriteFile(
		workspaceJSONPath,
		[]byte(`{"folder":"file:///Users/alice/source/cursor%20repo"}`),
		0o644,
	); err != nil {
		t.Fatalf("WriteFile workspace json: %v", err)
	}

	dbPath := filepath.Join(workspaceDir, "state.vscdb")
	db, err := sql.Open("sqlite3", "file:"+dbPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("sql.Open workspace db: %v", err)
	}

	statements := []string{
		"CREATE TABLE ItemTable(key TEXT UNIQUE, value BLOB)",
		`INSERT INTO ItemTable(key, value) VALUES ('composer.composerData.allComposers', '{"allComposers":[{"composerId":"33333333-3333-4333-8333-333333333333","name":"Composer Workspace Title","createdAt":1710000000200,"lastUpdatedAt":1710000000300,"subtitle":"cursor repo","isArchived":true}],"selectedComposerId":"33333333-3333-4333-8333-333333333333"}')`,
		`INSERT INTO ItemTable(key, value) VALUES ('workbench.panel.aichat.view.aichat.chatdata', '{"tabs":[{"tabId":"tab-a","chatTitle":"Legacy Title","bubbles":[{"type":"user","text":"legacy question"},{"type":"ai","text":"legacy answer"}]},{"tabId":"empty","chatTitle":"Skip","bubbles":[]}]}')`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatalf("exec workspace statement %q: %v", statement, err)
		}
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close workspace db: %v", err)
	}
}

// TestDiscoverKeepsAChatWhoseStoredBubblesCannotBeRead covers a probe that fails
// rather than answering. The scan rebuilds the record set from what Discover
// returns, so a chat left out here loses the record it already had: one busy
// database while Cursor checkpoints would take a conversation out of the index
// until a later pass succeeded.
func TestDiscoverKeepsAChatWhoseStoredBubblesCannotBeRead(t *testing.T) {
	rootDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", t.TempDir())

	globalDBPath := filepath.Join(rootDir, "globalStorage", "state.vscdb")
	if err := os.MkdirAll(filepath.Dir(globalDBPath), 0o755); err != nil {
		t.Fatalf("MkdirAll global db dir: %v", err)
	}

	unreadableComposerID := "77777777-7777-4777-8777-777777777777"
	writeRows := func(t *testing.T, bubbleValue string) {
		t.Helper()

		db, err := sql.Open("sqlite3", "file:"+globalDBPath+"?_busy_timeout=5000")
		if err != nil {
			t.Fatalf("sql.Open global db: %v", err)
		}

		for _, statement := range []string{
			"CREATE TABLE IF NOT EXISTS ItemTable(key TEXT UNIQUE, value BLOB)",
			"CREATE TABLE IF NOT EXISTS cursorDiskKV(key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)",
			`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + unreadableComposerID + `', '{"composerId":"` + unreadableComposerID + `","name":"Unreadable","createdAt":1710000000400,"fullConversationHeadersOnly":[]}')`,
			`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:` + unreadableComposerID + `:u-1', ` + bubbleValue + `)`,
		} {
			if _, err := db.Exec(statement); err != nil {
				_ = db.Close()
				t.Fatalf("exec statement %q: %v", statement, err)
			}
		}

		if err := db.Close(); err != nil {
			t.Fatalf("close global db: %v", err)
		}
	}

	path := BuildVirtualPath(RootHash(rootDir), VirtualKindComposer, unreadableComposerID)
	parser := New()

	// One pass reads the chat and gives the parser a stamp to fall back on.
	writeRows(t, `'{"_v":3,"type":1,"bubbleId":"u-1","text":"the question"}'`)
	firstPass, err := parser.Discover(context.Background(), nil)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	readableStamp := conversation.FileStamp{Size: 0, Mtime: time.Time{}}

	for _, candidate := range firstPass {
		if candidate.Path == path {
			readableStamp = candidate.Stamp
		}
	}

	if readableStamp.Size == 0 {
		t.Fatalf("the readable pass did not admit the chat: %#v", candidatePaths(firstPass))
	}

	// Then the row becomes one that no pass can read. A busy database or a NULL
	// value looks like this from the parser's side.
	writeRows(t, "NULL")
	candidates, err := parser.Discover(context.Background(), nil)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	if !slices.Contains(candidatePaths(candidates), path) {
		t.Fatalf(
			"a chat with bubbles that could not be read was dropped from Discover: %#v",
			candidatePaths(candidates),
		)
	}

	for _, candidate := range candidates {
		if candidate.Path == path && !candidate.Stamp.Equal(readableStamp) {
			t.Fatalf(
				"stamp = %+v, want the stamp the last readable pass gave it, %+v: an unequal stamp re-runs the scan and changes the engine's fingerprint",
				candidate.Stamp,
				readableStamp,
			)
		}
	}

	// A cold parser still finds a row in the chat's key range. The read cannot
	// classify the row as empty, so discovery must keep the candidate and let the
	// stream report that the stored conversation cannot be read.
	coldCandidates, err := New().Discover(context.Background(), nil)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	if !slices.Contains(candidatePaths(coldCandidates), path) {
		t.Fatalf(
			"a cold chat with a stored row that could not be classified was dropped from Discover: %#v",
			candidatePaths(coldCandidates),
		)
	}
}

// TestComposerRecordCarriesACreationTimeWhenCursorNeverStampedAnUpdate covers the
// listing order. A listing sorts by UpdatedAt descending, and the chats this
// parser admits by their stored bubbles are exactly the ones Cursor never gave a
// lastUpdatedAt, so taking that field alone puts the 2,189-message agent run at
// the zero time and last of roughly 2,470 records.
func TestComposerRecordCarriesACreationTimeWhenCursorNeverStampedAnUpdate(t *testing.T) {
	rootDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", t.TempDir())

	globalDBPath := filepath.Join(rootDir, "globalStorage", "state.vscdb")
	if err := os.MkdirAll(filepath.Dir(globalDBPath), 0o755); err != nil {
		t.Fatalf("MkdirAll global db dir: %v", err)
	}

	db, err := sql.Open("sqlite3", "file:"+globalDBPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("sql.Open global db: %v", err)
	}

	unstampedComposerID := "88888888-8888-4888-8888-888888888888"

	statements := []string{
		"CREATE TABLE ItemTable(key TEXT UNIQUE, value BLOB)",
		"CREATE TABLE cursorDiskKV(key TEXT UNIQUE, value BLOB)",
		`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + unstampedComposerID + `', '{"composerId":"` + unstampedComposerID + `","name":"Unstamped","createdAt":1710000000400,"fullConversationHeadersOnly":[]}')`,
		`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:` + unstampedComposerID + `:u-1', '{"_v":3,"type":1,"bubbleId":"u-1","text":"the question","createdAt":"2026-05-06T05:00:00.000Z"}')`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatalf("exec statement %q: %v", statement, err)
		}
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close global db: %v", err)
	}

	parser := New()
	candidates, err := parser.Discover(context.Background(), nil)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	path := findPathContaining(t, candidatePaths(candidates), unstampedComposerID)
	var stamp conversation.FileStamp

	for _, candidate := range candidates {
		if candidate.Path == path {
			stamp = candidate.Stamp
		}
	}

	record, ok := parser.ScanRecord(path, stamp)
	if !ok {
		t.Fatalf("ScanRecord(%q) ok = false", path)
	}

	if record.UpdatedAt.IsZero() {
		t.Fatal("UpdatedAt is the zero time. The chat then sorts below every dated conversation")
	}

	if !record.UpdatedAt.Equal(time.UnixMilli(1710000000400).UTC()) {
		t.Fatalf("UpdatedAt = %v, want the chat's creation time", record.UpdatedAt)
	}
}

// TestComposerStampMovesWhenAnUnreferencedBubbleArrives covers a chat that gains
// a bubble its header does not reference. Assembly reads the whole key range, so
// the chat has changed, and a stamp taken from the reference list and
// `lastUpdatedAt` alone would leave the old transcript in the index and in
// semantic search for good.
func TestComposerStampMovesWhenAnUnreferencedBubbleArrives(t *testing.T) {
	rootDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", t.TempDir())
	globalDBPath := filepath.Join(rootDir, "globalStorage", "state.vscdb")
	if err := os.MkdirAll(filepath.Dir(globalDBPath), 0o755); err != nil {
		t.Fatalf("MkdirAll global db dir: %v", err)
	}

	composerID := "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa"
	exec := func(t *testing.T, statements []string) {
		t.Helper()

		db, err := sql.Open("sqlite3", "file:"+globalDBPath+"?_busy_timeout=5000")
		if err != nil {
			t.Fatalf("sql.Open global db: %v", err)
		}

		for _, statement := range statements {
			if _, err := db.Exec(statement); err != nil {
				_ = db.Close()
				t.Fatalf("exec %q: %v", statement, err)
			}
		}

		if err := db.Close(); err != nil {
			t.Fatalf("close global db: %v", err)
		}
	}
	stampFor := func(t *testing.T, parser *Parser) conversation.FileStamp {
		t.Helper()

		candidates, err := parser.Discover(context.Background(), nil)
		if err != nil {
			t.Fatalf("Discover returned error: %v", err)
		}

		path := findPathContaining(t, candidatePaths(candidates), composerID)
		for _, candidate := range candidates {
			if candidate.Path == path {
				return candidate.Stamp
			}
		}

		t.Fatalf("no candidate for %q", path)

		return conversation.FileStamp{Size: 0, Mtime: time.Time{}}
	}

	// A chat with a header that references one bubble and a fixed lastUpdatedAt.
	exec(
		t,
		[]string{
			"CREATE TABLE ItemTable(key TEXT UNIQUE, value BLOB)",
			"CREATE TABLE cursorDiskKV(key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)",
			`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + composerID + `', '{"composerId":"` + composerID + `","name":"Chat","createdAt":1710000000000,"lastUpdatedAt":1710000000100,"fullConversationHeadersOnly":[{"bubbleId":"b-1","type":1}]}')`,
			`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:` + composerID + `:b-1', '{"_v":3,"type":1,"bubbleId":"b-1","text":"the question"}')`,
		},
	)
	parser := New()
	before := stampFor(t, parser)

	// Cursor adds a bubble the header does not reference, and it changes neither the
	// reference list nor lastUpdatedAt.
	exec(
		t,
		[]string{
			`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:` + composerID + `:b-2', '{"_v":3,"type":2,"bubbleId":"b-2","text":"the unreferenced answer"}')`,
		},
	)
	after := stampFor(t, parser)

	if before.Equal(after) {
		t.Fatalf(
			"stamp %+v is unchanged after the chat gained an unreferenced bubble, and the scan keeps the old transcript",
			before,
		)
	}

	// Cursor replaces one stored row without changing the row count or header
	// timestamp. The stamp still has to move because search must re-index the new
	// text.
	exec(
		t,
		[]string{
			`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:` + composerID + `:b-2', '{"_v":3,"type":2,"bubbleId":"b-2","text":"the replacement answer"}')`,
		},
	)
	afterRewrite := stampFor(t, parser)
	if after.Equal(afterRewrite) {
		t.Fatalf(
			"stamp %+v is unchanged after one stored bubble was rewritten, so search keeps the old content",
			after,
		)
	}
}

func TestParserReadsComposerMetadataFromGlobalComposerHeaders(t *testing.T) {
	rootDir := t.TempDir()
	projectsDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", projectsDir)

	globalOnlyID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	createCursorParserGlobalDBWithStatements(
		t,
		filepath.Join(rootDir, "globalStorage", "state.vscdb"),
		[]string{
			composerHeadersTableDDL,
			`INSERT INTO composerHeaders VALUES ('` + globalOnlyID + `', 'ws', 1710000000000, 1710000000100, 1, 0, 0, 0, '{"name":"Global Title","subtitle":"repo","isArchived":true,"workspaceIdentifier":{"uri":{"fsPath":"/Users/alice/source/global repo","path":"/Users/alice/source/global repo"}}}')`,
			`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + globalOnlyID + `', '{"composerId":"` + globalOnlyID + `","name":"","createdAt":1710000000000,"lastUpdatedAt":1710000000100,"fullConversationHeadersOnly":[{"bubbleId":"global-user","type":1}]}')`,
		},
	)

	record := scanOneComposerRecord(t, globalOnlyID)
	if record.WorkspaceRoot != filepath.FromSlash("/Users/alice/source/global repo") {
		t.Fatalf("record WorkspaceRoot = %q, want the global workspace root", record.WorkspaceRoot)
	}

	if record.Title != "Global Title" {
		t.Fatalf("record Title = %q, want Global Title", record.Title)
	}

	if !record.Archived {
		t.Fatal("record Archived = false, want true")
	}
}

// Finding 3: a metadata-only change must move the candidate stamp, because the
// scan reuses the cached record whenever the stamp is unchanged.
func TestParserStampFollowsGlobalMetadataTimestamp(t *testing.T) {
	rootDir := t.TempDir()
	projectsDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", projectsDir)

	renamedID := "99999999-9999-4999-8999-999999999999"
	globalDBPath := filepath.Join(rootDir, "globalStorage", "state.vscdb")
	// The record's own lastUpdatedAt stays at 1710000000100 while the global
	// table has moved on to 1710000999000. A rename or an archive looks like this on
	// disk.
	createCursorParserGlobalDBWithStatements(
		t,
		globalDBPath,
		[]string{
			composerHeadersTableDDL,
			`INSERT INTO composerHeaders VALUES ('` + renamedID + `', 'ws', 1710000000000, 1710000999000, 0, 0, 0, 0, '{"name":"Renamed"}')`,
			`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + renamedID + `', '{"composerId":"` + renamedID + `","name":"","createdAt":1710000000000,"lastUpdatedAt":1710000000100,"fullConversationHeadersOnly":[{"bubbleId":"b1","type":1}]}')`,
		},
	)

	stamp := findComposerStamp(t, renamedID)
	want := msToTime(1710000999000)
	if !stamp.Mtime.Equal(want) {
		t.Fatalf(
			"stamp Mtime = %s, want the global metadata timestamp %s; a rename would leave the cached record in place",
			stamp.Mtime,
			want,
		)
	}
}

func findComposerStamp(t *testing.T, composerID string) conversation.FileStamp {
	t.Helper()

	parser := New()
	candidates, err := parser.Discover(context.Background(), nil)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	for _, candidate := range candidates {
		if strings.Contains(candidate.Path, composerID) {
			return candidate.Stamp
		}
	}

	t.Fatalf("no candidate for composer %q in %#v", composerID, candidatePaths(candidates))

	return conversation.FileStamp{Size: 0, Mtime: time.Time{}}
}

func scanOneComposerRecord(t *testing.T, composerID string) conversation.Record {
	t.Helper()

	parser := New()
	candidates, err := parser.Discover(context.Background(), nil)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	for _, candidate := range candidates {
		if !strings.Contains(candidate.Path, composerID) {
			continue
		}

		record, ok := parser.ScanRecord(candidate.Path, candidate.Stamp)
		if !ok {
			t.Fatalf("ScanRecord(%q) ok = false, want true", candidate.Path)
		}

		return record
	}

	t.Fatalf("no candidate for composer %q in %#v", composerID, candidatePaths(candidates))

	return conversation.Record{}
}

const composerHeadersTableDDL = "CREATE TABLE composerHeaders(composerId TEXT PRIMARY KEY, workspaceId TEXT, createdAt INTEGER, lastUpdatedAt INTEGER, isArchived INTEGER, isSubagent INTEGER, recency INTEGER, checkpointAt INTEGER, value TEXT)"

func createCursorParserGlobalDBWithStatements(t *testing.T, dbPath string, extra []string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("MkdirAll global db dir: %v", err)
	}

	db, err := sql.Open("sqlite3", "file:"+dbPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("sql.Open global db: %v", err)
	}

	statements := []string{
		"CREATE TABLE ItemTable(key TEXT UNIQUE, value BLOB)",
		"CREATE TABLE cursorDiskKV(key TEXT UNIQUE, value BLOB)",
	}

	statements = append(statements, extra...)
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatalf("exec global statement %q: %v", statement, err)
		}
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close global db: %v", err)
	}
}

func TestDiscoverComposersReportsSharedStockFailureOnce(t *testing.T) {
	rootDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", t.TempDir())
	globalDBPath := filepath.Join(rootDir, "globalStorage", "state.vscdb")
	composerIDs := []string{
		"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		"cccccccc-cccc-4ccc-8ccc-cccccccccccc",
	}

	statements := make([]string, 0, len(composerIDs)*2)
	for _, composerID := range composerIDs {
		statements = append(
			statements,
			`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:`+composerID+`', '{"composerId":"`+composerID+`","name":"Composer","createdAt":1710000000000,"fullConversationHeadersOnly":[{"bubbleId":"bubble-1","type":1}]}')`,
			`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:`+composerID+`:bubble-1', '{"_v":3,"bubbleId":"bubble-1","type":1,"text":"question"}')`,
		)
	}

	createCursorParserGlobalDBWithStatements(t, globalDBPath, statements)

	parser := New()
	initial, err := parser.Discover(t.Context(), nil)
	if err != nil {
		t.Fatalf("initial Discover returned error: %v", err)
	}

	initialComposers := 0

	for _, candidate := range initial {
		if strings.Contains(candidate.Path, "/composer/") {
			initialComposers++
		}
	}

	if initialComposers != len(composerIDs) {
		t.Fatalf("initial composer candidates = %d, want %d", initialComposers, len(composerIDs))
	}

	priorStamps := make(map[string]conversation.FileStamp, len(initial)-1)
	priorComposerCount := 0
	omittedPath := ""

	for _, candidate := range initial {
		if !strings.Contains(candidate.Path, "/composer/") {
			continue
		}

		if priorComposerCount == 2 {
			omittedPath = candidate.Path
			continue
		}

		priorStamps[candidate.Path] = candidate.Stamp
		priorComposerCount++
	}

	parser.mu.Lock()
	delete(parser.composerStamps, omittedPath)
	parser.mu.Unlock()

	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	execCursorParserStatements(
		t,
		globalDBPath,
		`UPDATE cursorDiskKV SET value = '{"composerId":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","name":"Changed","createdAt":1710000000000,"fullConversationHeadersOnly":[{"bubbleId":"bubble-1","type":1}]}' WHERE key = 'composerData:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa'`,
	)
	writer, err := sql.Open("sqlite3", "file:"+globalDBPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("open locking database: %v", err)
	}

	if _, err := writer.Exec("BEGIN EXCLUSIVE"); err != nil {
		_ = writer.Close()
		t.Fatalf("lock global database: %v", err)
	}

	t.Cleanup(func() {
		_, _ = writer.Exec("ROLLBACK")
		_ = writer.Close()
	})

	const contentionTimeout = 10 * time.Millisecond
	ctx := cursorstore.WithSQLiteBusyTimeout(t.Context(), contentionTimeout)
	current, err := parser.DiscoverCached(ctx, nil, nil)
	if err != nil {
		t.Fatalf("failed DiscoverCached returned error: %v", err)
	}

	composerCandidates := make([]conversation.ScanCandidate, 0, len(current))
	for _, candidate := range current {
		if strings.Contains(candidate.Path, "/composer/") {
			composerCandidates = append(composerCandidates, candidate)
		}
	}

	if len(composerCandidates) != len(priorStamps) {
		t.Fatalf(
			"failed composer candidates = %d, want %d preserved composers: %#v logs=%s",
			len(composerCandidates),
			len(priorStamps),
			candidatePaths(current),
			logs.String(),
		)
	}

	for _, candidate := range composerCandidates {
		prior, ok := priorStamps[candidate.Path]
		if !ok || !candidate.Stamp.Equal(prior) {
			t.Fatalf(
				"candidate %q stamp = %+v, want prior %+v",
				candidate.Path,
				candidate.Stamp,
				prior,
			)
		}
	}

	logBody := logs.String()
	if count := strings.Count(logBody, "composer_global_discovery_failed"); count != 1 {
		t.Fatalf("shared warning count = %d, want 1: %s", count, logBody)
	}

	for _, want := range []string{
		globalDBPath,
		`"preserved":2`,
		`"omitted":1`,
		`"err":`,
	} {
		if !strings.Contains(logBody, want) {
			t.Fatalf("shared warning missing %q: %s", want, logBody)
		}
	}
}

func execCursorParserStatements(t *testing.T, dbPath string, statements ...string) {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+dbPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("open database: %v", err)
	}

	defer func() { _ = db.Close() }()

	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("exec statement %q: %v", statement, err)
		}
	}
}

// Finding 1: a metadata table Clyde cannot read must cost that store's metadata,
// not the index. Discover feeds one scan shared by every provider, and an error
// from any provider discards the whole pass, so a Cursor schema change would stop
// Claude and Codex conversations from ever being indexed again.
func TestParserKeepsDiscoveringWhenGlobalMetadataIsUnreadable(t *testing.T) {
	rootDir := t.TempDir()
	projectsDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", projectsDir)

	transcriptPath := writeCursorJSONLTranscript(
		t,
		projectsDir,
		"Users-alice-source-repo",
		jsonlOnlyConversationID,
		[]string{
			`{"role":"user","message":{"content":[{"type":"text","text":"still indexed"}]}}`,
		},
	)

	brokenID := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	createCursorParserGlobalDBWithStatements(
		t,
		filepath.Join(rootDir, "globalStorage", "state.vscdb"),
		[]string{
			// The table is present but has none of the columns Clyde reads. A Cursor schema change looks like this.
			"CREATE TABLE composerHeaders(composerId TEXT PRIMARY KEY, somethingElse TEXT)",
			`INSERT INTO composerHeaders VALUES ('` + brokenID + `', 'x')`,
			`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + brokenID + `', '{"composerId":"` + brokenID + `","name":"Still Named","createdAt":1710000000000,"lastUpdatedAt":1710000000100,"fullConversationHeadersOnly":[{"bubbleId":"b1","type":1}]}')`,
		},
	)

	parser := New()
	candidates, err := parser.Discover(context.Background(), nil)
	if err != nil {
		t.Fatalf(
			"Discover returned error %v; an unreadable metadata table must not stop the scan for every provider",
			err,
		)
	}

	paths := candidatePaths(candidates)
	if !slices.Contains(paths, transcriptPath) {
		t.Fatalf("transcript candidate lost to a metadata failure: %#v", paths)
	}

	composerPath := findPathContaining(t, paths, brokenID)
	var stamp conversation.FileStamp

	for _, candidate := range candidates {
		if candidate.Path == composerPath {
			stamp = candidate.Stamp
		}
	}

	record, ok := parser.ScanRecord(composerPath, stamp)
	if !ok {
		t.Fatalf(
			"ScanRecord(%q) ok = false, want the chat kept with what its own record supplies",
			composerPath,
		)
	}

	if record.Title != "Still Named" {
		t.Fatalf("record Title = %q, want the title from the chat's own record", record.Title)
	}

	if record.WorkspaceRoot != "" {
		t.Fatalf(
			"record WorkspaceRoot = %q, want empty rather than invented when metadata is unreadable",
			record.WorkspaceRoot,
		)
	}
}

// Finding 3: Cursor marks a dispatched agent on its own record. The transcript
// path has to infer this from the path shape; here it is stated outright.
func TestParserMarksSubagentComposersFromTheGlobalFlag(t *testing.T) {
	rootDir := t.TempDir()
	projectsDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", projectsDir)

	subagentID := "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	ownID := "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	createCursorParserGlobalDBWithStatements(
		t,
		filepath.Join(rootDir, "globalStorage", "state.vscdb"),
		[]string{
			composerHeadersTableDDL,
			`INSERT INTO composerHeaders VALUES ('` + subagentID + `', 'ws', 1710000000000, 1710000000100, 0, 1, 0, 0, '{"name":"Dispatched"}')`,
			`INSERT INTO composerHeaders VALUES ('` + ownID + `', 'ws', 1710000000000, 1710000000100, 0, 0, 0, 0, '{"name":"Mine"}')`,
			`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + subagentID + `', '{"composerId":"` + subagentID + `","name":"Dispatched","createdAt":1710000000000,"lastUpdatedAt":1710000000100,"fullConversationHeadersOnly":[{"bubbleId":"b1","type":1}]}')`,
			`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + ownID + `', '{"composerId":"` + ownID + `","name":"Mine","createdAt":1710000000000,"lastUpdatedAt":1710000000100,"fullConversationHeadersOnly":[{"bubbleId":"b1","type":1}]}')`,
		},
	)

	if origin := scanOneComposerRecord(
		t,
		subagentID,
	).Origin; origin != conversation.OriginSubagent {
		t.Fatalf("subagent composer Origin = %v, want OriginSubagent", origin)
	}

	if origin := scanOneComposerRecord(t, ownID).Origin; origin == conversation.OriginSubagent {
		t.Fatalf("ordinary composer Origin = %v, want it left alone", origin)
	}
}

// Blocker 2: a metadata read that failed is not a chat with no workspace. The
// scan rebuilds the whole record set from this pass, so writing the blank would
// replace a record that had a workspace root with one that never regains it.
func TestParserKeepsThePriorRecordWhenMetadataCannotBeRead(t *testing.T) {
	rootDir := t.TempDir()
	projectsDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", projectsDir)

	brokenID := "ffffffff-ffff-4fff-8fff-ffffffffffff"
	createCursorParserGlobalDBWithStatements(
		t,
		filepath.Join(rootDir, "globalStorage", "state.vscdb"),
		[]string{
			"CREATE TABLE composerHeaders(composerId TEXT PRIMARY KEY, somethingElse TEXT)",
			`INSERT INTO composerHeaders VALUES ('` + brokenID + `', 'x')`,
			`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + brokenID + `', '{"composerId":"` + brokenID + `","name":"Named","createdAt":1710000000000,"lastUpdatedAt":1710000000100,"fullConversationHeadersOnly":[{"bubbleId":"b1","type":1}]}')`,
		},
	)

	path := BuildVirtualPath(RootHash(rootDir), VirtualKindComposer, brokenID)
	priorRecord := conversation.Record{
		ID:            conversation.DerivedID(providerid.ProviderCursor, brokenID, path),
		Provider:      providerid.ProviderCursor,
		NativeID:      brokenID,
		Title:         "Named",
		WorkspaceRoot: filepath.FromSlash("/Users/alice/source/known"),
		ArtifactPath:  path,
		ArtifactKind:  "cursor_composer",
		Origin:        conversation.OriginSubagent,
		Archived:      true,
	}

	parser := New()
	candidates, err := parser.Discover(
		context.Background(),
		map[string]conversation.Record{path: priorRecord},
	)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	var stamp conversation.FileStamp

	for _, candidate := range candidates {
		if candidate.Path == path {
			stamp = candidate.Stamp
		}
	}

	record, ok := parser.ScanRecord(path, stamp)
	if !ok {
		t.Fatalf("ScanRecord(%q) ok = false, want the prior record kept", path)
	}

	if record.WorkspaceRoot != priorRecord.WorkspaceRoot {
		t.Fatalf(
			"WorkspaceRoot = %q, want the prior %q kept rather than blanked by a failed read",
			record.WorkspaceRoot,
			priorRecord.WorkspaceRoot,
		)
	}

	if record.Origin != conversation.OriginSubagent {
		t.Fatalf("Origin = %v, want the prior origin kept", record.Origin)
	}

	if !record.Archived {
		t.Fatal("Archived = false, want the prior flag kept")
	}
}

// TestComposerStampMovesWhenTheLatestRequestIDChanges covers an incremental
// refresh that would otherwise reuse a stale record. Retrying a turn gives the
// chat a new latest request id while the stored row count stays put, and
// `lastUpdatedAt` is null on 52.5% of chats, and the stamp's time is frozen for
// exactly those. The record would then keep a request id the chat no longer has,
// and resolving the new one would miss the index and fall through to the
// provider's live store.
//
// It runs the scan rather than the helper, because a change key that the scan
// never reads has no effect.
func TestComposerStampMovesWhenTheLatestRequestIDChanges(t *testing.T) {
	rootDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", t.TempDir())
	globalDBPath := filepath.Join(rootDir, "globalStorage", "state.vscdb")

	retriedComposerID := "99999999-9999-4999-8999-999999999999"
	composerRow := func(latestRequest string) string {
		return `{"composerId":"` + retriedComposerID + `","name":"Retried","createdAt":1710000000400,` +
			`"latestChatGenerationUUID":"` + latestRequest + `",` +
			`"fullConversationHeadersOnly":[{"bubbleId":"b-1","type":1},{"bubbleId":"b-2","type":2}]}`
	}

	// A chat with a turn count and an absent lastUpdatedAt that do not move while its
	// latest request id does. Retrying a turn leaves this combination behind.
	stampFor := func(t *testing.T, latestRequest string) conversation.FileStamp {
		t.Helper()

		if err := os.RemoveAll(filepath.Dir(globalDBPath)); err != nil {
			t.Fatalf("RemoveAll global db dir: %v", err)
		}

		if err := os.MkdirAll(filepath.Dir(globalDBPath), 0o755); err != nil {
			t.Fatalf("MkdirAll global db dir: %v", err)
		}

		db, err := sql.Open("sqlite3", "file:"+globalDBPath+"?_busy_timeout=5000")
		if err != nil {
			t.Fatalf("sql.Open global db: %v", err)
		}

		for _, statement := range []string{
			"CREATE TABLE ItemTable(key TEXT UNIQUE, value BLOB)",
			"CREATE TABLE cursorDiskKV(key TEXT UNIQUE, value BLOB)",
			`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + retriedComposerID + `', '` + composerRow(
				latestRequest,
			) + `')`,
			`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:` + retriedComposerID + `:b-1', '{"_v":3,"type":1,"bubbleId":"b-1","text":"q"}')`,
			`INSERT INTO cursorDiskKV(key, value) VALUES ('bubbleId:` + retriedComposerID + `:b-2', '{"_v":3,"type":2,"bubbleId":"b-2","text":"a"}')`,
		} {
			if _, err := db.Exec(statement); err != nil {
				_ = db.Close()
				t.Fatalf("exec %q: %v", statement, err)
			}
		}

		if err := db.Close(); err != nil {
			t.Fatalf("close global db: %v", err)
		}

		candidates, err := New().Discover(context.Background(), nil)
		if err != nil {
			t.Fatalf("Discover returned error: %v", err)
		}

		path := findPathContaining(t, candidatePaths(candidates), retriedComposerID)
		for _, candidate := range candidates {
			if candidate.Path == path {
				return candidate.Stamp
			}
		}

		t.Fatalf("no candidate for %q", path)

		return conversation.FileStamp{Size: 0, Mtime: time.Time{}}
	}

	before := stampFor(t, "request-a")
	after := stampFor(t, "request-b")
	if before.Equal(after) {
		t.Fatalf(
			"stamp %+v is unchanged after the chat's latest request id changed, and the scan would reuse the stale record",
			before,
		)
	}

	if again := stampFor(t, "request-b"); !again.Equal(after) {
		t.Fatalf("stamp %+v then %+v for an unchanged chat, want the same stamp", after, again)
	}
}

func TestJSONLTranscriptInheritsLatestRequestIDFromComposerHeader(t *testing.T) {
	rootDir := t.TempDir()
	projectsDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", projectsDir)

	chatID := "a1c1b004-e8ed-40fe-ba21-b9fe049b32fb"
	req1 := "11111111-95e6-4172-8124-8dee93c58b48"
	req2 := "174a2844-95e6-4172-8124-8dee93c58b48"
	jsonlPath := writeCursorJSONLTranscript(
		t,
		projectsDir,
		"Users-alice-source-configs",
		chatID,
		[]string{
			`{"role":"user","message":{"content":[{"type":"text","text":"auto apply work status"}]}}`,
			`{"role":"assistant","message":{"content":[{"type":"text","text":"checking status"}]}}`,
		},
	)

	globalDBPath := filepath.Join(rootDir, "globalStorage", "state.vscdb")
	writeComposerLatestGenerationDB(t, globalDBPath, chatID, req1)

	parser := New()
	candidates, err := parser.DiscoverCached(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("initial DiscoverCached returned error: %v", err)
	}

	prior := make(map[string]conversation.Record, len(candidates))
	priorStamps := make(map[string]conversation.FileStamp, len(candidates))

	for _, candidate := range candidates {
		priorStamps[candidate.Path] = candidate.Stamp
		if record, ok := parser.ScanRecord(candidate.Path, candidate.Stamp); ok {
			prior[candidate.Path] = record
		}
	}

	firstRecord, ok := prior[jsonlPath]
	if !ok {
		t.Fatalf("missing scanned JSONL record for %s", jsonlPath)
	}

	if firstRecord.ArtifactKind != artifactKindCursorAgent {
		t.Fatalf("artifact kind = %q, want %q", firstRecord.ArtifactKind, artifactKindCursorAgent)
	}

	if firstRecord.LatestRequestID != req1 {
		t.Fatalf("LatestRequestID = %q, want %q", firstRecord.LatestRequestID, req1)
	}

	writeComposerLatestGenerationDB(t, globalDBPath, chatID, req2)
	writtenAt(t, globalDBPath, time.Now().Add(2*time.Second))

	updatedCandidates, err := parser.DiscoverCached(context.Background(), prior, priorStamps)
	if err != nil {
		t.Fatalf("second DiscoverCached returned error: %v", err)
	}

	var matchedCandidate *conversation.ScanCandidate

	for i := range updatedCandidates {
		if updatedCandidates[i].Path == jsonlPath {
			matchedCandidate = &updatedCandidates[i]

			break
		}
	}

	if matchedCandidate == nil {
		t.Fatalf("missing JSONL candidate for %s on incremental refresh", jsonlPath)
	}

	if !matchedCandidate.MetadataChanged {
		t.Fatal("MetadataChanged = false after latestChatGenerationUUID changed, want true")
	}

	updatedRecord, ok := parser.ScanRecord(matchedCandidate.Path, matchedCandidate.Stamp)
	if !ok {
		t.Fatalf("ScanRecord failed for updated JSONL %s", jsonlPath)
	}

	if updatedRecord.LatestRequestID != req2 {
		t.Fatalf("updated LatestRequestID = %q, want %q", updatedRecord.LatestRequestID, req2)
	}
}

func TestJSONLTranscriptPreservesLatestRequestIDAcrossCachedSQLiteAndReadFailure(t *testing.T) {
	rootDir := t.TempDir()
	projectsDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", projectsDir)

	chatID := "b2c2b004-e8ed-40fe-ba21-b9fe049b32fb"
	reqID := "474a2844-95e6-4172-8124-8dee93c58b48"
	jsonlPath := writeCursorJSONLTranscript(
		t,
		projectsDir,
		"Users-alice-source-configs",
		chatID,
		[]string{
			`{"role":"user","message":{"content":[{"type":"text","text":"cached check"}]}}`,
		},
	)

	globalDBPath := filepath.Join(rootDir, "globalStorage", "state.vscdb")
	writeComposerLatestGenerationDB(t, globalDBPath, chatID, reqID)

	parser := New()
	candidates, err := parser.DiscoverCached(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("initial DiscoverCached returned error: %v", err)
	}

	prior := make(map[string]conversation.Record, len(candidates))
	priorStamps := make(map[string]conversation.FileStamp, len(candidates))

	for _, candidate := range candidates {
		priorStamps[candidate.Path] = candidate.Stamp
		if record, ok := parser.ScanRecord(candidate.Path, candidate.Stamp); ok {
			prior[candidate.Path] = record
		}
	}

	// Unchanged SQLite takes the discoverCachedSQLite fast path and must keep LatestRequestID.
	cachedCandidates, err := parser.DiscoverCached(context.Background(), prior, priorStamps)
	if err != nil {
		t.Fatalf("cached DiscoverCached returned error: %v", err)
	}

	for _, candidate := range cachedCandidates {
		if candidate.Path != jsonlPath {
			continue
		}

		if candidate.MetadataChanged {
			t.Fatal("MetadataChanged = true on unchanged cached SQLite pass, want false")
		}

		record, ok := parser.ScanRecord(candidate.Path, candidate.Stamp)
		if !ok || record.LatestRequestID != reqID {
			t.Fatalf("cached ScanRecord = (%+v, %v), want LatestRequestID %q", record, ok, reqID)
		}
	}

	// An unreadable global DB on a cold parser must preserve prior LatestRequestID.
	if err := os.Chmod(globalDBPath, 0o000); err != nil {
		t.Fatalf("chmod 0000 global db: %v", err)
	}

	t.Cleanup(func() { _ = os.Chmod(globalDBPath, 0o600) })

	coldParser := New()
	recoveredCandidates, err := coldParser.Discover(context.Background(), prior)
	if err != nil {
		t.Fatalf("Discover with unreadable global db returned error: %v", err)
	}

	for _, candidate := range recoveredCandidates {
		if candidate.Path != jsonlPath {
			continue
		}

		record, ok := coldParser.ScanRecord(candidate.Path, candidate.Stamp)
		if !ok || record.LatestRequestID != reqID {
			t.Fatalf(
				"unreadable-db ScanRecord = (%+v, %v), want preserved LatestRequestID %q",
				record,
				ok,
				reqID,
			)
		}
	}
}

// TestJSONLTranscriptRefreshesLatestRequestIDAfterUnreadableGlobalDBPass covers a
// refresh that follows a pass which could not read the global database. The
// unreadable pass keeps the prior request ID. The source checkpoints from that pass
// must not match on the recovery pass, because the recovery pass must read the
// composer header again and pick up the new request ID.
func TestJSONLTranscriptRefreshesLatestRequestIDAfterUnreadableGlobalDBPass(t *testing.T) {
	rootDir := t.TempDir()
	projectsDir := t.TempDir()
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", rootDir)
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", projectsDir)

	chatID := "c3c3b004-e8ed-40fe-ba21-b9fe049b32fb"
	req1 := "11111111-aaaa-4aaa-8aaa-111111111111"
	req2 := "22222222-bbbb-4bbb-8bbb-222222222222"
	jsonlPath := writeCursorJSONLTranscript(
		t,
		projectsDir,
		"Users-alice-source-configs",
		chatID,
		[]string{
			`{"role":"user","message":{"content":[{"type":"text","text":"unreadable pass"}]}}`,
		},
	)

	globalDBPath := filepath.Join(rootDir, "globalStorage", "state.vscdb")
	writeComposerLatestGenerationDB(t, globalDBPath, chatID, req1)

	parser := New()
	firstCandidates, err := parser.DiscoverCached(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("initial DiscoverCached returned error: %v", err)
	}

	firstRecords, firstStamps := scanRefreshState(t, parser, firstCandidates)
	if firstRecords[jsonlPath].LatestRequestID != req1 {
		t.Fatalf(
			"initial LatestRequestID = %q, want %q",
			firstRecords[jsonlPath].LatestRequestID,
			req1,
		)
	}

	// The header moves to req2 while the global database becomes unreadable.
	writeComposerLatestGenerationDB(t, globalDBPath, chatID, req2)
	writtenAt(t, globalDBPath, time.Now().Add(2*time.Second))
	if err := os.Chmod(globalDBPath, 0o000); err != nil {
		t.Fatalf("chmod 0000 global db: %v", err)
	}

	t.Cleanup(func() { _ = os.Chmod(globalDBPath, 0o600) })

	unreadableCandidates, err := parser.DiscoverCached(
		context.Background(),
		firstRecords,
		firstStamps,
	)
	if err != nil {
		t.Fatalf("unreadable-db DiscoverCached returned error: %v", err)
	}

	unreadableRecords, unreadableStamps := scanRefreshState(t, parser, unreadableCandidates)
	if unreadableRecords[jsonlPath].LatestRequestID != req1 {
		t.Fatalf(
			"unreadable-pass LatestRequestID = %q, want the prior %q kept",
			unreadableRecords[jsonlPath].LatestRequestID,
			req1,
		)
	}

	// The recovery pass reads the global database again and must see req2.
	if err := os.Chmod(globalDBPath, 0o600); err != nil {
		t.Fatalf("chmod 0600 global db: %v", err)
	}

	recoveredCandidates, err := parser.DiscoverCached(
		context.Background(),
		unreadableRecords,
		unreadableStamps,
	)
	if err != nil {
		t.Fatalf("recovery DiscoverCached returned error: %v", err)
	}

	var recovered *conversation.ScanCandidate

	for i := range recoveredCandidates {
		if recoveredCandidates[i].Path == jsonlPath {
			recovered = &recoveredCandidates[i]

			break
		}
	}

	if recovered == nil {
		t.Fatalf("missing JSONL candidate for %s on recovery pass", jsonlPath)
	}

	if !recovered.MetadataChanged {
		t.Fatal(
			"MetadataChanged = false on the recovery pass, want true after the header moved to req2",
		)
	}

	record, ok := parser.ScanRecord(recovered.Path, recovered.Stamp)
	if !ok {
		t.Fatalf("ScanRecord failed for recovered JSONL %s", jsonlPath)
	}

	if record.LatestRequestID != req2 {
		t.Fatalf("recovered LatestRequestID = %q, want %q", record.LatestRequestID, req2)
	}
}

// scanRefreshState scans each candidate and returns the records and stamps keyed by
// artifact path, in the shape DiscoverCached takes as its prior input.
func scanRefreshState(
	t *testing.T,
	parser *Parser,
	candidates []conversation.ScanCandidate,
) (map[string]conversation.Record, map[string]conversation.FileStamp) {
	t.Helper()

	records := make(map[string]conversation.Record, len(candidates))
	stamps := make(map[string]conversation.FileStamp, len(candidates))

	for _, candidate := range candidates {
		stamps[candidate.Path] = candidate.Stamp
		record, ok := parser.ScanRecord(candidate.Path, candidate.Stamp)
		if !ok {
			continue
		}

		records[candidate.Path] = record
	}

	return records, stamps
}

func writeComposerLatestGenerationDB(
	t *testing.T,
	dbPath string,
	composerID string,
	latestRequestID string,
) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("MkdirAll global db dir: %v", err)
	}

	db, err := sql.Open("sqlite3", "file:"+dbPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("sql.Open global db: %v", err)
	}

	defer func() { _ = db.Close() }()

	composerValue := `{"composerId":"` + composerID + `","name":"Auto apply work status",` +
		`"createdAt":1789410497331,"lastUpdatedAt":1796521797342,` +
		`"latestChatGenerationUUID":"` + latestRequestID + `","fullConversationHeadersOnly":[]}`
	for _, statement := range []string{
		"CREATE TABLE IF NOT EXISTS ItemTable(key TEXT UNIQUE, value BLOB)",
		"CREATE TABLE IF NOT EXISTS cursorDiskKV(key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)",
		`INSERT INTO cursorDiskKV(key, value) VALUES ('composerData:` + composerID + `', '` + composerValue + `')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("exec %q: %v", statement, err)
		}
	}
}
