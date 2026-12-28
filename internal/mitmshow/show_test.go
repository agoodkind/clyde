package mitmshow

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/mitm/capture"
	"goodkind.io/clyde/internal/util"
)

//go:embed testdata/wal_request.sql
var walRequestSQL string

func TestClassifyIDByShape(t *testing.T) {
	cases := []struct {
		input string
		want  IDKind
	}{
		{"chatcmpl-abcdef0123456789", IDKindClyde},
		{"chatcmpl-", IDKindClyde},
		{"req_01HABCDEFGHJKMNPQRSTVWXYZ", IDKindUpstream},
		{"req_", IDKindUpstream},
		{"550e8400-e29b-41d4-a716-446655440000", IDKindCursor},
		{"550E8400-E29B-41D4-A716-446655440000", IDKindCursor},
		{"unknown-shape", IDKindAny},
		{"", IDKindAny},
	}
	for _, tc := range cases {
		t.Run(
			tc.input,
			func(t *testing.T) {
				got := ClassifyID(tc.input)
				if got != tc.want {
					t.Fatalf("ClassifyID(%q) = %q, want %q", tc.input, got, tc.want)
				}
			},
		)
	}
}

// fixtureConfig writes a synthetic concern log tree under tmp and returns a
// config that points the lookup at it.
func fixtureConfig(t *testing.T, tmp string) *config.Config {
	t.Helper()
	logsRoot := filepath.Join(tmp, "logs")
	if err := os.MkdirAll(
		filepath.Join(logsRoot, "adapter", "providers", "anthropic"),
		0o755,
	); err != nil {
		t.Fatalf("mkdir adapter/providers/anthropic: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(logsRoot, "adapter", "http"), 0o755); err != nil {
		t.Fatalf("mkdir adapter/http: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(logsRoot, "adapter", "chat"), 0o755); err != nil {
		t.Fatalf("mkdir adapter/chat: %v", err)
	}

	if err := os.MkdirAll(
		filepath.Join(tmp, "mitm", "raw", "api.anthropic.com"),
		0o755,
	); err != nil {
		t.Fatalf("mkdir mitm raw: %v", err)
	}

	daemonLog := filepath.Join(tmp, "clyde-daemon.jsonl")
	if err := os.WriteFile(daemonLog, []byte(""), 0o600); err != nil {
		t.Fatalf("write daemon log: %v", err)
	}

	return &config.Config{
		Logging: config.LoggingConfig{
			Paths: config.LoggingPaths{
				Daemon: daemonLog,
			},
		},
		MITM: config.MITMConfig{
			CaptureDir: filepath.Join(tmp, "mitm"),
		},
	}
}

func TestRunShowFindsMatchesInRequestAndErrorsLogs(t *testing.T) {
	tmp := t.TempDir()
	cfg := fixtureConfig(t, tmp)
	logsRoot := filepath.Join(tmp, "logs")

	clydeID := "chatcmpl-abc123"
	traceID := "trace-xyz"
	upstreamID := "req_upstream"

	requestLine := fmt.Sprintf(
		`{"request_id":%q,"trace_id":%q,"upstream_request_id":%q,"event":"hit"}`,
		clydeID,
		traceID,
		upstreamID,
	)
	if err := os.WriteFile(
		filepath.Join(logsRoot, "adapter", "providers", "anthropic", "request.jsonl"),
		[]byte(requestLine+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write request log: %v", err)
	}

	errorLine := fmt.Sprintf(`{"request_id":%q,"event":"err"}`, clydeID)
	if err := os.WriteFile(
		filepath.Join(logsRoot, "adapter", "http", "errors.jsonl"),
		[]byte(errorLine+"\n"+`{"request_id":"chatcmpl-other"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write errors log: %v", err)
	}

	output, err := Lookup(context.Background(), cfg, clydeID)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}

	got := RenderText(output)
	if !strings.Contains(got, requestLine) {
		t.Fatalf("request log line missing in output: %q", got)
	}

	if !strings.Contains(got, errorLine) {
		t.Fatalf("errors log line missing in output: %q", got)
	}

	if strings.Contains(got, "chatcmpl-other") {
		t.Fatalf("other request id leaked into output: %q", got)
	}

	if !strings.Contains(got, "id kind   : clyde") {
		t.Fatalf("kind line missing: %q", got)
	}

	if !strings.Contains(got, "trace_id           : "+traceID) {
		t.Fatalf("trace id correlation missing: %q", got)
	}
}

func TestRunShowJSONShape(t *testing.T) {
	tmp := t.TempDir()
	cfg := fixtureConfig(t, tmp)
	logsRoot := filepath.Join(tmp, "logs")

	clydeID := "chatcmpl-json01"
	requestLine := fmt.Sprintf(`{"request_id":%q,"trace_id":"t1"}`, clydeID)
	if err := os.WriteFile(
		filepath.Join(logsRoot, "adapter", "providers", "anthropic", "request.jsonl"),
		[]byte(requestLine+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write request log: %v", err)
	}

	renderedOutput, err := Lookup(context.Background(), cfg, clydeID)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}

	body, err := json.Marshal(renderedOutput)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var got ShowOutput
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, string(body))
	}

	if got.Query != clydeID {
		t.Fatalf("query=%q want %q", got.Query, clydeID)
	}

	if got.Kind != IDKindClyde {
		t.Fatalf("kind=%q want clyde", got.Kind)
	}

	if got.Correlation.ClydeRequestID != clydeID {
		t.Fatalf("correlation.clyde_request_id=%q want %q", got.Correlation.ClydeRequestID, clydeID)
	}

	if got.Correlation.TraceID != "t1" {
		t.Fatalf("correlation.trace_id=%q want t1", got.Correlation.TraceID)
	}

	if len(got.Passes) != 1 {
		t.Fatalf("passes=%d want 1", len(got.Passes))
	}

	requestSection := findSection(
		t,
		got.Passes[0].Sections,
		"adapter anthropic provider request log",
	)
	if len(requestSection.Matches) != 1 || requestSection.Matches[0] != requestLine {
		t.Fatalf("request section matches=%v want [%q]", requestSection.Matches, requestLine)
	}

	errorsSection := findSection(t, got.Passes[0].Sections, "adapter http errors log")
	if len(errorsSection.Matches) != 0 {
		t.Fatalf("errors section should be empty; got %v", errorsSection.Matches)
	}
}

func TestRunShowExpandsToUpstreamRequestID(t *testing.T) {
	tmp := t.TempDir()
	cfg := fixtureConfig(t, tmp)
	logsRoot := filepath.Join(tmp, "logs")

	clydeID := "chatcmpl-fanout01"
	upstreamID := "req_fanout02"
	clydeLine := fmt.Sprintf(`{"request_id":%q,"upstream_request_id":%q}`, clydeID, upstreamID)
	if err := os.WriteFile(
		filepath.Join(logsRoot, "adapter", "providers", "anthropic", "request.jsonl"),
		[]byte(clydeLine+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write request log: %v", err)
	}

	upstreamErrorLine := fmt.Sprintf(
		`{"upstream_request_id":%q,"event":"upstream_err"}`,
		upstreamID,
	)
	if err := os.WriteFile(
		filepath.Join(logsRoot, "adapter", "http", "errors.jsonl"),
		[]byte(upstreamErrorLine+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write errors log: %v", err)
	}

	renderedOutput, err := Lookup(context.Background(), cfg, clydeID)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}

	body, err := json.Marshal(renderedOutput)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var got ShowOutput
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, string(body))
	}

	if len(got.Passes) != 2 {
		t.Fatalf("passes=%d want 2 (initial + expansion)", len(got.Passes))
	}

	if got.Passes[0].ID != clydeID {
		t.Fatalf("first pass id=%q want %q", got.Passes[0].ID, clydeID)
	}

	if got.Passes[1].ID != upstreamID {
		t.Fatalf("second pass id=%q want %q", got.Passes[1].ID, upstreamID)
	}

	expansionRequest := findSection(
		t,
		got.Passes[0].Sections,
		"adapter anthropic provider request log",
	)
	if len(expansionRequest.Matches) != 1 || expansionRequest.Matches[0] != clydeLine {
		t.Fatalf("first pass should match clyde line; got %v", expansionRequest.Matches)
	}

	expansionErrors := findSection(t, got.Passes[1].Sections, "adapter http errors log")
	if len(expansionErrors.Matches) != 1 || expansionErrors.Matches[0] != upstreamErrorLine {
		t.Fatalf("second pass should match upstream error line; got %v", expansionErrors.Matches)
	}

	if got.Correlation.ClydeRequestID != clydeID {
		t.Fatalf("correlation.clyde_request_id=%q want %q", got.Correlation.ClydeRequestID, clydeID)
	}

	if got.Correlation.UpstreamRequestID != upstreamID {
		t.Fatalf(
			"correlation.upstream_request_id=%q want %q",
			got.Correlation.UpstreamRequestID,
			upstreamID,
		)
	}
}

func findSection(t *testing.T, sections []Section, name string) Section {
	t.Helper()

	for _, section := range sections {
		if section.Source == name {
			return section
		}
	}

	t.Fatalf("section %q not found", name)

	return Section{Source: "", Path: "", Matches: nil}
}

func writeHourFileExchange(t *testing.T, captureDir string, record capture.Record) {
	t.Helper()

	store, err := capture.Open(
		context.Background(),
		capture.Config{
			Dir: captureDir,
			Now: func() time.Time { return record.Timestamp },
		},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatalf("capture.Open: %v", err)
	}

	if err := store.StartWriter(context.Background()); err != nil {
		t.Fatalf("StartWriter: %v", err)
	}

	store.Record(record)
	if err := store.Close(context.Background(), "test"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestShowFindsRequestInOlderHourFile(t *testing.T) {
	tmp := t.TempDir()
	cfg := fixtureConfig(t, tmp)
	olderTime := time.Date(2026, time.December, 6, 10, 0, 0, 0, time.UTC)
	newerTime := time.Date(2026, time.December, 6, 11, 0, 0, 0, time.UTC)
	writeHourFileExchange(
		t,
		cfg.MITM.CaptureDir,
		capture.Record{Timestamp: olderTime, Client: "mitm", RequestID: "older-request"},
	)
	writeHourFileExchange(
		t,
		cfg.MITM.CaptureDir,
		capture.Record{Timestamp: newerTime, Client: "mitm", RequestID: "newer-request"},
	)

	output, err := Lookup(context.Background(), cfg, "older-request")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}

	rows := output.Passes[0].Capture.Rows
	if len(rows) != 1 {
		t.Fatalf("capture rows = %+v, want one row", rows)
	}

	if rows[0].RequestID != "older-request" || rows[0].Timestamp != olderTime.UnixNano() {
		t.Fatalf(
			"capture row = %+v, want request_id older-request at %d",
			rows[0],
			olderTime.UnixNano(),
		)
	}
}

func TestShowFindsRequestInHourFileWriteAheadLog(t *testing.T) {
	tmp := t.TempDir()
	cfg := fixtureConfig(t, tmp)
	hour := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	writeHourFileExchange(
		t,
		cfg.MITM.CaptureDir,
		capture.Record{Timestamp: hour, Client: "mitm", RequestID: "checkpointed-request"},
	)
	hourFilePath := capture.SegmentPath(cfg.MITM.CaptureDir, hour)
	writer, err := sql.Open("sqlite3", "file:"+hourFilePath+"?_journal_mode=WAL")
	if err != nil {
		t.Fatalf("open hour file writer: %v", err)
	}

	t.Cleanup(func() { _ = writer.Close() })
	if _, err := writer.Exec(walRequestSQL); err != nil {
		t.Fatalf("write request into the write-ahead log: %v", err)
	}

	if !util.SQLiteHasActiveWAL(hourFilePath) {
		t.Fatalf("%s has no active write-ahead log", hourFilePath)
	}

	output, err := Lookup(context.Background(), cfg, "wal-request")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}

	rows := output.Passes[0].Capture.Rows
	if len(rows) != 1 || rows[0].RequestID != "wal-request" {
		t.Fatalf("capture rows = %+v, want request_id wal-request", rows)
	}
}

func TestShowSkipsHourFileDeletedAfterListing(t *testing.T) {
	captureDir := t.TempDir()

	hours := []time.Time{
		time.Date(2026, time.December, 6, 9, 0, 0, 0, time.UTC),
		time.Date(2026, time.December, 6, 10, 0, 0, 0, time.UTC),
		time.Date(2026, time.December, 6, 11, 0, 0, 0, time.UTC),
	}
	for _, hour := range hours {
		writeHourFileExchange(
			t,
			captureDir,
			capture.Record{Timestamp: hour, Client: "mitm", TraceID: "shared-trace"},
		)
	}

	paths, err := capture.SegmentPaths(captureDir)
	if err != nil {
		t.Fatalf("SegmentPaths: %v", err)
	}

	deletedPath := filepath.Join(capture.SegmentDirectory(captureDir), "capture-2026120610.db")
	if err := os.Remove(deletedPath); err != nil {
		t.Fatalf("remove %s: %v", deletedPath, err)
	}

	rows := searchCaptureFiles(context.Background(), paths, "shared-trace")
	if len(rows) != 2 {
		t.Fatalf("capture rows = %+v, want two rows", rows)
	}

	if rows[0].Timestamp != hours[2].UnixNano() || rows[1].Timestamp != hours[0].UnixNano() {
		t.Fatalf(
			"capture row timestamps = %d, %d, want %d, %d",
			rows[0].Timestamp,
			rows[1].Timestamp,
			hours[2].UnixNano(),
			hours[0].UnixNano(),
		)
	}
}

func TestLookupSearchesEveryConcernLog(t *testing.T) {
	root := t.TempDir()
	cfg := fixtureConfig(t, root)
	line := `{"msg":"adapter.provider.execution_failed","request_id":"chatcmpl-any","trace_id":"t9"}`
	if err := os.WriteFile(
		filepath.Join(root, "logs", "adapter", "http", "ingress.jsonl"),
		[]byte(line+"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	output, err := Lookup(context.Background(), cfg, "chatcmpl-any")
	if err != nil {
		t.Fatal(err)
	}

	section := findSection(t, output.Passes[0].Sections, "other concern logs")
	if len(section.Matches) != 1 || section.Matches[0] != line ||
		output.Correlation.TraceID != "t9" {
		t.Fatalf("matches = %v, trace = %q", section.Matches, output.Correlation.TraceID)
	}
}
