package parser

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
)

const (
	grokTestUser            = "grok-copy-557 first user message"
	grokTestAssistant       = "grok-copy-557 first reply"
	grokTestResumeUser      = "grok-copy-557 resumed user message"
	grokTestResumeAssistant = "grok-copy-557 resumed reply"
)

func TestGrokBuildDiscoverySearchAndExportChooseLatestCopy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", "")
	t.Setenv("CLYDE_CURSOR_PROJECTS_DIRS", "")

	registry := conversation.NewRegistry()
	registry.Register(New())
	index := conversation.NewIndex(registry, config.NewConfigWithDefaults().Conversation)
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	first := []string{grokTestUser, grokTestAssistant}
	resumed := append(append([]string(nil), first...), grokTestResumeUser, grokTestResumeAssistant)

	grokPath := writeGrokPromptSession(t, home, base, first)
	assertGrokSearchExport(t, index, grokPath, first)

	cursorPath := writeGrokMirror(
		t,
		filepath.Join(home, ".cursor", "projects"),
		base.Add(time.Hour),
		resumed,
	)
	assertGrokSearchExport(t, index, cursorPath, resumed)

	writeGrokMirror(t, filepath.Join(home, ".cursor", "projects"), base.Add(time.Hour), first)
	writeGrokPromptSession(t, home, base.Add(2*time.Hour), resumed)
	assertGrokSearchExport(t, index, grokPath, resumed)

	mirroredRoot := filepath.Join(home, ".grok", "agent-host-daemon", "projects")
	grokMirrorPath := writeGrokMirror(t, mirroredRoot, base.Add(3*time.Hour), resumed)
	assertGrokSearchExport(t, index, grokMirrorPath, resumed)
}

func TestGrokSessionResolutionHonorsCursorDataOverride(t *testing.T) {
	fixtureRoot := t.TempDir()
	t.Setenv("HOME", fixtureRoot)
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", "")
	path := writeGrokPromptSession(
		t,
		fixtureRoot,
		time.Unix(1_800_000_000, 0),
		[]string{grokTestUser},
	)

	parser := New()
	if _, found := parser.ScanRecord(path, conversation.FileStamp{}); !found {
		t.Fatal("default roots did not resolve the Grok session path")
	}

	t.Setenv("CLYDE_CURSOR_DATA_DIRS", t.TempDir())
	if _, found := New().ScanRecord(path, conversation.FileStamp{}); found {
		t.Fatal("direct Grok resolution ignored the Cursor data override")
	}

	if _, found := parser.ScanRecord(path, conversation.FileStamp{}); found {
		t.Fatal("previous Grok resolution ignored the Cursor data override")
	}
}

func assertGrokSearchExport(
	t *testing.T,
	index *conversation.Index,
	path string,
	orderedText []string,
) {
	t.Helper()
	ctx := context.Background()
	if err := index.Refresh(ctx); err != nil {
		t.Fatalf("refresh conversation index: %v", err)
	}

	matches, err := index.SearchRawText(
		ctx,
		conversation.SearchConversationsOptions{Query: orderedText[len(orderedText)-1]},
	)
	if err != nil {
		t.Fatalf("search for latest reply: %v", err)
	}

	if len(matches.Matches) != 1 {
		t.Fatalf("search returned %d matches, want one", len(matches.Matches))
	}

	record := matches.Matches[0].Record
	if want := "cursor:" + sharedConversationID; record.ID != want || record.ArtifactPath != path {
		t.Fatalf(
			"search matched ID %q at %q, want %q at %q",
			record.ID,
			record.ArtifactPath,
			want,
			path,
		)
	}

	listed, err := index.List(ctx)
	if err != nil {
		t.Fatalf("list refreshed conversations: %v", err)
	}

	if len(listed) != 1 || listed[0].ID != record.ID {
		t.Fatalf("listed %v, want one stable conversation ID %q", listed, record.ID)
	}

	resolved, err := index.ResolveForExport(ctx, record.ID)
	if err != nil {
		t.Fatalf("resolve search result for export: %v", err)
	}

	body, err := index.Export(
		resolved,
		conversation.ExportOptions{
			Format:  conversation.ExportFormatPlainText,
			Content: conversation.NewContentKindSet(conversation.ContentKindChat),
		},
	)
	if err != nil {
		t.Fatalf("export matched conversation: %v", err)
	}

	previous := -1

	for _, message := range orderedText {
		position := strings.Index(string(body), message)
		if position <= previous || strings.Count(string(body), message) != 1 {
			t.Fatalf("export body %q does not contain %q once in transcript order", body, message)
		}

		previous = position
	}
}

func writeGrokMirror(t *testing.T, projects string, updated time.Time, messages []string) string {
	t.Helper()

	lines := make([]string, 0, len(messages))
	for index, message := range messages {
		lines = append(
			lines,
			fmt.Sprintf(
				`{"role":%q,"message":{"content":[{"type":"text","text":%q}]}}`,
				grokTestRole(index),
				message,
			),
		)
	}

	path := writeCursorJSONLTranscript(t, projects, "fixture", sharedConversationID, lines)
	if err := os.Chtimes(path, updated, updated); err != nil {
		t.Fatalf("set Cursor fixture update time: %v", err)
	}

	return path
}

func writeGrokPromptSession(
	t *testing.T,
	home string,
	updated time.Time,
	messages []string,
) string {
	t.Helper()
	dir := filepath.Join(home, ".grok", "agent-host-daemon", "sessions", sharedConversationID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create Grok Build session directory: %v", err)
	}

	meta, err := json.Marshal(grokSessionMetadata{
		SessionID:      sharedConversationID,
		Title:          "Grok Build fixture",
		WorkspacePaths: []string{"/example"},
		CreatedAtMs:    updated.Add(-time.Hour).UnixMilli(),
		UpdatedAtMs:    updated.UnixMilli(),
		Archived:       false,
	})
	if err != nil {
		t.Fatalf("encode Grok Build metadata: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, grokSessionMetadataFile), meta, 0o600); err != nil {
		t.Fatalf("write Grok Build metadata: %v", err)
	}

	path := filepath.Join(dir, grokSessionDatabase)
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open Grok Build fixture database: %v", err)
	}

	defer func() { _ = db.Close() }()
	if _, err := db.Exec(
		"CREATE TABLE IF NOT EXISTS cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)",
	); err != nil {
		t.Fatalf("create Grok Build fixture table: %v", err)
	}

	for index, message := range messages {
		data := []byte(fmt.Sprintf(`{"role":%q,"content":%q}`, grokTestRole(index), message))
		digest := sha256.Sum256(data)
		const insert = "INSERT OR REPLACE INTO cursorDiskKV VALUES (?, ?)"
		if _, err := db.Exec(
			insert,
			"agentKv:blob:"+hex.EncodeToString(digest[:]),
			data,
		); err != nil {
			t.Fatalf("write Grok Build fixture blob: %v", err)
		}

		if _, err := db.Exec(
			insert,
			fmt.Sprintf("agentHost:prompt:%012d", index),
			digest[:],
		); err != nil {
			t.Fatalf("write Grok Build fixture prompt reference: %v", err)
		}
	}

	return path
}

func grokTestRole(index int) string {
	if index%2 == 0 {
		return "user"
	}

	return "assistant"
}
