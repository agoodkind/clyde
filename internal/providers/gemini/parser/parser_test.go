package parser

import (
	"context"
	"database/sql"
	_ "embed"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"google.golang.org/protobuf/encoding/protowire"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/providerid"
	geministore "goodkind.io/clyde/internal/providers/gemini/store"
	"goodkind.io/clyde/internal/transcript"
)

//go:embed testdata_schema_test.sql
var testSchemaSQL string

//go:embed testdata_insert_trajectory_test.sql
var testInsertTrajectorySQL string

//go:embed testdata_insert_summary_test.sql
var testInsertSummarySQL string

func TestDiscoverDeduplicatesAcrossRoots(t *testing.T) {
	geminiHome := t.TempDir()
	t.Setenv(geministore.EnvGeminiHome, geminiHome)

	const sharedUUID = "11111111-1111-4111-8111-111111111111"

	// Write a legacy overview.txt in antigravity-ide and a full SQLite .db in antigravity-cli.
	ideOverview := filepath.Join(
		geminiHome,
		"antigravity-ide",
		"brain",
		sharedUUID,
		".system_generated",
		"logs",
		"overview.txt",
	)
	writeTestFile(
		t,
		ideOverview,
		`{"step_index":0,"type":"USER_INPUT","created_at":"2026-04-10T10:00:00Z","content":"Legacy prompt"}`+"\n",
	)

	cliDB := filepath.Join(geminiHome, "antigravity-cli", "conversations", sharedUUID+".db")
	createTestTrajectoryDB(
		t,
		cliDB,
		sharedUUID,
		"",
		"Modern CLI prompt",
		"gemini-4-neon",
		sharedUUID+"-0",
		"resp-1",
	)

	geminiParser := New()
	candidates, err := geminiParser.Discover(context.Background(), nil)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	if len(candidates) != 1 {
		t.Fatalf("len(candidates) = %d, want 1 (deduplicated)", len(candidates))
	}

	if candidates[0].Path != cliDB {
		t.Fatalf("candidate path = %q, want %q", candidates[0].Path, cliDB)
	}

	record, ok := geminiParser.ScanRecord(candidates[0].Path, candidates[0].Stamp)
	if !ok {
		t.Fatal("ScanRecord returned false")
	}

	if record.ID != "gemini:"+sharedUUID {
		t.Fatalf("record.ID = %q, want %q", record.ID, "gemini:"+sharedUUID)
	}

	if record.Provider != providerid.ProviderGemini {
		t.Fatalf("record.Provider = %v, want ProviderGemini", record.Provider)
	}

	if record.ArtifactKind != geministore.ArtifactKindTrajectoryDB {
		t.Fatalf(
			"record.ArtifactKind = %q, want %q",
			record.ArtifactKind,
			geministore.ArtifactKindTrajectoryDB,
		)
	}

	if record.Model != "gemini-4-neon" {
		t.Fatalf("record.Model = %q, want gemini-4-neon", record.Model)
	}

	if record.LatestRequestID != sharedUUID+"-0" {
		t.Fatalf("record.LatestRequestID = %q, want %q", record.LatestRequestID, sharedUUID+"-0")
	}

	if record.WorkspaceRoot != "/Users/demo/repo" {
		t.Fatalf("record.WorkspaceRoot = %q, want /Users/demo/repo", record.WorkspaceRoot)
	}

	if record.CreatedAt.IsZero() {
		t.Fatal("record.CreatedAt is zero, want decoded timestamp")
	}
}

func TestDiscoverAndScanLineageMetadataAndGeminiCLI(t *testing.T) {
	geminiHome := t.TempDir()
	t.Setenv(geministore.EnvGeminiHome, geminiHome)

	const (
		parentUUID   = "22222222-2222-4222-8222-222222222222"
		forkUUID     = "33333333-3333-4333-8333-333333333333"
		subagentUUID = "44444444-4444-4444-8444-444444444444"
		legacyUUID   = "55555555-5555-4555-8555-555555555555"
	)

	cliRoot := filepath.Join(geminiHome, "antigravity-cli")
	parentDB := filepath.Join(cliRoot, "conversations", parentUUID+".db")
	forkDB := filepath.Join(cliRoot, "conversations", forkUUID+".db")
	subagentDB := filepath.Join(cliRoot, "conversations", subagentUUID+".db")

	createTestTrajectoryDB(
		t,
		parentDB,
		parentUUID,
		"",
		"Parent prompt",
		"gemini-4-neon",
		parentUUID+"-0",
		"resp-parent",
	)
	createTestTrajectoryDB(
		t,
		forkDB,
		forkUUID,
		parentUUID,
		"Fork prompt",
		"gemini-4-neon",
		forkUUID+"-0",
		"resp-fork",
	)
	createTestTrajectoryDB(
		t,
		subagentDB,
		subagentUUID,
		"",
		"Subagent task",
		"gemini-4-neon",
		subagentUUID+"-0",
		"resp-sub",
	)

	// Parent brain subagent descriptor linking subagentUUID -> parentUUID.
	subagentJSON := filepath.Join(
		cliRoot,
		"brain",
		parentUUID,
		".system_generated",
		"subagents",
		subagentUUID+".json",
	)
	writeTestFile(
		t,
		subagentJSON,
		`{"conversationId":"`+subagentUUID+`","subagentDescriptor":{"typeName":"research","role":"Investigator"}}`,
	)

	// Annotation overriding parent title and setting archived=true.
	writeTestFile(
		t,
		filepath.Join(cliRoot, "annotations", parentUUID+".pbtxt"),
		"title: \"Renamed Parent\"\narchived: true\n",
	)

	// Legacy April 2026 overview.txt in antigravity root.
	overviewPath := filepath.Join(
		geminiHome,
		"antigravity",
		"brain",
		legacyUUID,
		".system_generated",
		"logs",
		"overview.txt",
	)
	writeTestFile(
		t,
		overviewPath,
		`{"step_index":0,"type":"USER_INPUT","created_at":"2026-04-12T10:00:00Z","content":"Legacy overview question"}`+"\n"+
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-04-12T10:00:05Z","content":"Legacy overview answer"}`+"\n",
	)

	// Standalone @google/gemini-cli session with .project_root.
	cliProjectDir := filepath.Join(geminiHome, "tmp", "demo-proj")
	writeTestFile(t, filepath.Join(cliProjectDir, ".project_root"), "/Users/demo/project\n")
	cliSessionPath := filepath.Join(cliProjectDir, "chats", "session-2026-12-05T10-00-aaaa.jsonl")
	writeTestFile(
		t,
		cliSessionPath,
		`{"sessionId":"cli-session-1","startTime":"2026-12-05T10:00:00Z","lastUpdated":"2026-12-05T10:01:00Z"}`+"\n"+
			`{"id":"m1","timestamp":"2026-12-05T10:00:01Z","type":"user","content":[{"text":"Hello CLI"}]}`+"\n"+
			`{"id":"m2","timestamp":"2026-12-05T10:00:02Z","type":"gemini","model":"gemini-2.5-pro","content":"Hi from CLI"}`+"\n",
	)

	geminiParser := New()
	candidates, err := geminiParser.DiscoverCached(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("DiscoverCached returned error: %v", err)
	}

	if len(candidates) != 5 {
		t.Fatalf("len(candidates) = %d, want 5", len(candidates))
	}

	recordsByID := make(map[string]conversation.Record, len(candidates))
	for _, candidate := range candidates {
		record, ok := geminiParser.ScanRecord(candidate.Path, candidate.Stamp)
		if !ok {
			t.Fatalf("ScanRecord(%q) returned false", candidate.Path)
		}

		recordsByID[record.ID] = record
	}

	parentRec := recordsByID["gemini:"+parentUUID]
	if parentRec.Title != "Renamed Parent" || !parentRec.Archived {
		t.Fatalf("parent record = %+v, want Renamed Parent archived=true", parentRec)
	}

	forkRec := recordsByID["gemini:"+forkUUID]
	if forkRec.Origin != conversation.OriginUser || forkRec.Lineage == nil ||
		forkRec.Lineage.Kind != conversation.ConversationLineageKindFork ||
		forkRec.Lineage.ParentNativeID != parentUUID {
		t.Fatalf("fork record lineage = %+v, origin = %v", forkRec.Lineage, forkRec.Origin)
	}

	subRec := recordsByID["gemini:"+subagentUUID]
	if subRec.Origin != conversation.OriginSubagent || subRec.Lineage == nil ||
		subRec.Lineage.Kind != conversation.ConversationLineageKindSpawn ||
		subRec.Lineage.ParentNativeID != parentUUID {
		t.Fatalf("subagent record lineage = %+v, origin = %v", subRec.Lineage, subRec.Origin)
	}

	cliRec := recordsByID["gemini:cli-session-1"]
	if cliRec.WorkspaceRoot != "/Users/demo/project" || cliRec.Model != "gemini-2.5-pro" {
		t.Fatalf(
			"cli record = %+v, want workspace /Users/demo/project and model gemini-2.5-pro",
			cliRec,
		)
	}

	// Verify MetadataChanged fires when annotation archive status flips.
	prior := map[string]conversation.Record{
		parentDB: {
			ID:           parentRec.ID,
			Provider:     providerid.ProviderGemini,
			NativeID:     parentUUID,
			Title:        "Renamed Parent",
			ArtifactPath: parentDB,
			Archived:     false,
		},
	}
	secondCandidates, err := geminiParser.Discover(context.Background(), prior)
	if err != nil {
		t.Fatalf("second Discover returned error: %v", err)
	}

	foundChanged := false

	for _, candidate := range secondCandidates {
		if candidate.Path == parentDB && candidate.MetadataChanged {
			foundChanged = true
		}
	}

	if !foundChanged {
		t.Fatal("expected MetadataChanged=true when archived status changed")
	}

	// Verify streaming on legacy overview and CLI session.
	legacyMsgs := collectStreamedMessages(t, geminiParser, overviewPath)
	if len(legacyMsgs) != 2 || legacyMsgs[0].Text != "Legacy overview question" {
		t.Fatalf("legacy streamed messages = %+v", legacyMsgs)
	}

	cliMsgs := collectStreamedMessages(t, geminiParser, cliSessionPath)
	if len(cliMsgs) != 2 || cliMsgs[1].Text != "Hi from CLI" {
		t.Fatalf("cli streamed messages = %+v", cliMsgs)
	}
}

func collectStreamedMessages(
	t *testing.T,
	geminiParser *Parser,
	path string,
) []transcript.Message {
	t.Helper()

	var out []transcript.Message

	for msg, err := range geminiParser.Stream(
		path,
		conversation.LoadOptions{
			IncludeSystemPrompts:       false,
			IncludeSystemMessages:      false,
			IncludeToolOutputs:         true,
			IncludeInjected:            false,
			HarnessTally:               nil,
			ResolveInjectedTranscripts: false,
		},
	) {
		if err != nil {
			t.Fatalf("Stream(%q) yielded error: %v", path, err)
		}

		out = append(out, msg)
	}

	return out
}

func writeTestFile(t *testing.T, path string, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func createTestTrajectoryDB(
	t *testing.T,
	dbPath string,
	cascadeID string,
	forkParentID string,
	userPrompt string,
	modelSlug string,
	requestID string,
	responseID string,
) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", dbPath, err)
	}

	database, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}

	defer func() { _ = database.Close() }()

	if _, err := database.Exec(testSchemaSQL); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	ts := testAppendVarint(nil, 1, uint64(time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC).Unix()))
	ws := testAppendBytes(nil, 1, []byte("file:///Users/demo/repo"))
	metaBlob := testAppendBytes(nil, 1, ws)
	metaBlob = testAppendBytes(metaBlob, 2, ts)
	metaBlob = testAppendBytes(metaBlob, 3, []byte(cascadeID))
	metaBlob = testAppendBytes(metaBlob, 6, []byte(cascadeID))

	var parentBlob []byte
	if forkParentID != "" {
		parentBlob = testAppendBytes(parentBlob, 1, []byte(forkParentID))
		parentBlob = testAppendVarint(parentBlob, 2, 1)
		parentBlob = testAppendBytes(parentBlob, 6, []byte(forkParentID))
	}

	usage := testAppendBytes(nil, 7, []byte(responseID))
	kvReq := testAppendBytes(testAppendBytes(nil, 1, []byte("request_id")), 2, []byte(requestID))
	genInner := testAppendBytes(nil, 4, usage)
	genInner = testAppendBytes(genInner, 19, []byte(modelSlug))
	genInner = testAppendBytes(genInner, 20, kvReq)
	genBlob := testAppendBytes(nil, 1, genInner)

	stepMeta := testAppendBytes(nil, 1, ts)
	stepMeta = testAppendBytes(stepMeta, 12, []byte("step-uuid-0"))
	stepMeta = testAppendBytes(stepMeta, 35, []byte(requestID))

	userInner := testAppendBytes(nil, 2, []byte(userPrompt))
	userPayload := testAppendBytes(nil, 19, userInner)

	plannerInner := testAppendBytes(nil, 1, []byte("Assistant reply"))
	plannerPayload := testAppendBytes(nil, 20, plannerInner)

	if _, err := database.Exec(
		testInsertTrajectorySQL,
		cascadeID,
		cascadeID,
		metaBlob,
		genBlob,
		stepMeta,
		userPayload,
		stepMeta,
		plannerPayload,
	); err != nil {
		t.Fatalf("insert trajectory rows: %v", err)
	}

	if len(parentBlob) > 0 {
		if _, err := database.Exec(testInsertSummarySQL, parentBlob); err != nil {
			t.Fatalf("insert parent reference: %v", err)
		}
	}
}

func testAppendVarint(dst []byte, num protowire.Number, val uint64) []byte {
	dst = protowire.AppendTag(dst, num, protowire.VarintType)

	return protowire.AppendVarint(dst, val)
}

func testAppendBytes(dst []byte, num protowire.Number, val []byte) []byte {
	dst = protowire.AppendTag(dst, num, protowire.BytesType)

	return protowire.AppendBytes(dst, val)
}
