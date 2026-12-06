package geministore

import (
	"context"
	"database/sql"
	_ "embed"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"goodkind.io/clyde/internal/transcript"
)

//go:embed testdata_trajectory_test.sql
var testTrajectorySchemaSQL string

//go:embed testdata_insert_trajectory_test.sql
var testInsertTrajectorySQL string

func TestTrajectoryDBHeaderStreamSpillAndRequestMatch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "conv-child.db")
	brainDir := filepath.Join(dir, "brain", "conv-child")
	spillPath := StepOutputPath(brainDir, 2)
	if err := os.MkdirAll(filepath.Dir(spillPath), 0o755); err != nil {
		t.Fatalf("mkdir spill dir: %v", err)
	}

	if err := os.WriteFile(spillPath, []byte("full un-truncated stdout"), 0o600); err != nil {
		t.Fatalf("write spill file: %v", err)
	}

	seedTestTrajectoryDB(t, dbPath)

	header, err := ReadTrajectoryHeader(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("ReadTrajectoryHeader() err = %v", err)
	}

	if header.CascadeID != "conv-child" || header.ForkParentID != "conv-parent" {
		t.Fatalf("header lineage = %#v", header)
	}

	if header.WorkspaceRoot != "/Users/alice/repo" || header.Model != "gemini-4-neon" {
		t.Fatalf("header metadata = %#v", header)
	}

	if header.LatestRequestID != "11111111-1111-1111-1111-111111111111-1" {
		t.Fatalf("LatestRequestID = %q", header.LatestRequestID)
	}

	tally := &transcript.HarnessStrips{Injected: 0, System: 0}
	messages, err := ReadTrajectoryConversation(
		context.Background(),
		dbPath,
		brainDir,
		LoadOptions{
			IncludeSystemPrompts:  true,
			IncludeSystemMessages: true,
			IncludeToolOutputs:    true,
			IncludeInjected:       false,
			HarnessTally:          tally,
		},
	)
	if err != nil {
		t.Fatalf("ReadTrajectoryConversation() err = %v", err)
	}

	if len(messages) != 5 {
		t.Fatalf(
			"len(messages) = %d, want 5 (sysprompt, user, assistant, checkpoint, error)",
			len(messages),
		)
	}

	if messages[0].Role != "system" || !strings.Contains(messages[0].Text, "identity") {
		t.Fatalf("messages[0] = %#v", messages[0])
	}

	if messages[1].Role != "user" || messages[1].Text != "run tests" {
		t.Fatalf("messages[1] = %#v", messages[1])
	}

	if messages[2].Role != "assistant" || messages[2].Thinking != "planning test run" ||
		len(messages[2].Tools) != 1 || messages[2].Tools[0].Output != "full un-truncated stdout" {
		t.Fatalf("messages[2] = %#v", messages[2])
	}

	if messages[3].Compaction == nil ||
		messages[3].Compaction.Kind != transcript.CompactionKindSummary ||
		messages[3].Compaction.PreTokens != 1500 {
		t.Fatalf("messages[3] compaction = %#v", messages[3].Compaction)
	}

	if messages[4].Role != "system" || !strings.Contains(messages[4].Text, "quota reached") {
		t.Fatalf("messages[4] = %#v", messages[4])
	}

	matchedReq, err := MatchRequestIDInTrajectoryDB(
		context.Background(),
		dbPath,
		"11111111-1111-1111-1111-111111111111-1",
	)
	if err != nil || !matchedReq {
		t.Fatalf("MatchRequestIDInTrajectoryDB(req) = (%v, %v), want (true, nil)", matchedReq, err)
	}

	matchedResp, err := MatchRequestIDInTrajectoryDB(
		context.Background(),
		dbPath,
		"RespTokenXYZ123",
	)
	if err != nil || !matchedResp {
		t.Fatalf(
			"MatchRequestIDInTrajectoryDB(resp) = (%v, %v), want (true, nil)",
			matchedResp,
			err,
		)
	}

	substringMiss, err := MatchRequestIDInTrajectoryDB(context.Background(), dbPath, "RespToken")
	if err != nil || substringMiss {
		t.Fatalf("substring must not match: (%v, %v)", substringMiss, err)
	}
}

func seedTestTrajectoryDB(t *testing.T, dbPath string) {
	t.Helper()

	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}

	defer func() { _ = db.Close() }()

	if _, err := db.ExecContext(context.Background(), testTrajectorySchemaSQL); err != nil {
		t.Fatalf("exec schema: %v", err)
	}

	wsInfo := appendBytes(nil, 1, []byte("file:///Users/alice/repo"))
	wsInfo = appendBytes(wsInfo, 2, []byte("file:///Users/alice/repo"))
	wsInfo = appendBytes(wsInfo, 4, []byte("main"))
	ts := appendVarint(appendVarint(nil, 1, 1796525122), 2, 0)
	metaBlob := appendBytes(nil, 1, wsInfo)
	metaBlob = appendBytes(metaBlob, 2, ts)
	metaBlob = appendBytes(metaBlob, 3, []byte("11111111-1111-1111-1111-111111111111"))
	metaBlob = appendBytes(metaBlob, 6, []byte("conv-child"))

	parentRef := appendBytes(nil, 1, []byte("00000000-0000-0000-0000-000000000000"))
	parentRef = appendVarint(parentRef, 2, 10)
	parentRef = appendBytes(parentRef, 6, []byte("conv-parent"))

	usage := appendVarint(nil, 2, 1000)
	usage = appendVarint(usage, 3, 200)
	usage = appendVarint(usage, 5, 500)
	usage = appendBytes(usage, 7, []byte("RespTokenXYZ123"))

	reqKV := appendBytes(
		appendBytes(nil, 1, []byte("request_id")),
		2,
		[]byte("11111111-1111-1111-1111-111111111111-1"),
	)
	genInner := appendBytes(nil, 4, usage)
	genInner = appendBytes(genInner, 19, []byte("gemini-4-neon"))
	genInner = appendBytes(genInner, 20, reqKV)
	genBlob := appendBytes(nil, 1, genInner)

	stepMeta0 := appendBytes(appendBytes(nil, 1, ts), 12, []byte("u-0"))
	secEntry := appendBytes(nil, 2, []byte("identity"))
	secMsg := appendBytes(nil, 2, secEntry)
	cfgInner := appendBytes(nil, 46, secMsg)
	cfgOuter := appendBytes(nil, 1, cfgInner)
	userInner := appendBytes(appendBytes(nil, 2, []byte("run tests")), 12, cfgOuter)
	userPayload := appendBytes(nil, 19, userInner)

	callMsg := appendBytes(nil, 1, []byte("call_1"))
	callMsg = appendBytes(callMsg, 2, []byte("run_command"))
	callMsg = appendBytes(callMsg, 3, []byte(`{"CommandLine":"go test ./..."}`))
	plannerInner := appendBytes(nil, 1, []byte("Running tests."))
	plannerInner = appendBytes(plannerInner, 3, []byte("planning test run"))
	plannerInner = appendBytes(plannerInner, 6, []byte("RespTokenXYZ123"))
	plannerInner = appendBytes(plannerInner, 7, callMsg)
	plannerPayload := appendBytes(nil, 20, plannerInner)
	stepMeta1 := appendBytes(appendBytes(nil, 1, ts), 35, []byte("RespTokenXYZ123"))

	stepMeta2 := appendBytes(appendBytes(nil, 1, ts), 4, callMsg)
	toolResInner := appendBytes(nil, 1, []byte("truncated preview"))
	toolResOuter := appendBytes(nil, 2, toolResInner)
	toolResPayload := appendBytes(nil, 140, toolResOuter)

	stepMeta3 := appendBytes(appendBytes(nil, 1, ts), 9, usage)
	cpInner := appendBytes(nil, 5, []byte("<summary>compacted state</summary>"))
	cpPayload := appendBytes(nil, 30, cpInner)

	errInner := appendBytes(nil, 1, []byte("quota reached"))
	errInner = appendBytes(errInner, 6, []byte("11111111-1111-1111-1111-111111111111-4"))
	errOuter := appendBytes(nil, 3, errInner)
	errPayload := appendBytes(nil, 24, errOuter)

	if _, err := db.ExecContext(
		context.Background(),
		testInsertTrajectorySQL,
		"11111111-1111-1111-1111-111111111111",
		"conv-child",
		metaBlob,
		parentRef,
		genBlob,
		stepMeta0,
		userPayload,
		stepMeta1,
		plannerPayload,
		stepMeta2,
		toolResPayload,
		stepMeta3,
		cpPayload,
		stepMeta0,
		errPayload,
	); err != nil {
		t.Fatalf("insert test trajectory rows: %v", err)
	}
}

func appendVarint(dst []byte, num protowire.Number, val uint64) []byte {
	dst = protowire.AppendTag(dst, num, protowire.VarintType)

	return protowire.AppendVarint(dst, val)
}

func appendBytes(dst []byte, num protowire.Number, val []byte) []byte {
	dst = protowire.AppendTag(dst, num, protowire.BytesType)

	return protowire.AppendBytes(dst, val)
}
