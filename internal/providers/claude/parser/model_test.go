package parser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/conversation"
)

func writeTranscript(t *testing.T, lines []string) (string, conversation.FileStamp) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	body := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat transcript: %v", err)
	}

	return path, conversation.FileStamp{Size: info.Size(), Mtime: info.ModTime()}
}

const (
	modelTestUserLine = `{"sessionId":"sess-model","cwd":"/repo","type":"user","timestamp":"2026-12-06T10:00:00Z","content":"first user line","message":{"role":"user","content":"first user line"}}`
	modelTestOpusLine = `{"sessionId":"sess-model","type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[]}}`
)

func TestScanRecordUsesLatestAssistantModel(t *testing.T) {
	t.Parallel()
	lines := []string{
		modelTestUserLine,
		modelTestOpusLine,
		`{"sessionId":"sess-model","type":"assistant","message":{"role":"assistant","model":"claude-sonnet-5-5","content":[]}}`,
		`{"sessionId":"sess-model","type":"assistant","message":{"role":"assistant","model":"<synthetic>","content":[]}}`,
	}
	path, stamp := writeTranscript(t, lines)

	record, ok := New().ScanRecord(path, stamp)
	if !ok {
		t.Fatalf("ScanRecord returned ok=false")
	}

	if record.Model != "claude-sonnet-5-5" {
		t.Fatalf("model = %q, want claude-sonnet-5-5", record.Model)
	}
}

func TestScanRecordKeepsHeaderModelWhenTailWindowHasNoModel(t *testing.T) {
	t.Parallel()
	toolResultText := strings.Repeat("x", 2*tailModelWindow)
	largeToolResult := `{"type":"user","message":{"role":"user","content":"` + toolResultText + `"}}`
	lines := []string{modelTestUserLine, modelTestOpusLine, largeToolResult}
	path, stamp := writeTranscript(t, lines)

	record, ok := New().ScanRecord(path, stamp)
	if !ok {
		t.Fatalf("ScanRecord returned ok=false")
	}

	if record.Model != "claude-opus-5-5" {
		t.Fatalf("model = %q, want the header model claude-opus-5-5", record.Model)
	}
}

func TestScanRecordLeavesModelEmptyWithoutAssistantLine(t *testing.T) {
	t.Parallel()
	path, stamp := writeTranscript(t, []string{modelTestUserLine})

	record, ok := New().ScanRecord(path, stamp)
	if !ok {
		t.Fatalf("ScanRecord returned ok=false")
	}

	if record.Model != "" {
		t.Fatalf("model = %q, want empty", record.Model)
	}
}

func TestNeedsModelRescanMarksCachedRecordsWithoutModel(t *testing.T) {
	t.Parallel()
	prior := map[string]conversation.Record{
		"/repo/without-model.jsonl": {Model: ""},
		"/repo/with-model.jsonl":    {Model: "claude-opus-5-5"},
	}

	cases := []struct {
		path string
		want bool
	}{
		{path: "/repo/without-model.jsonl", want: true},
		{path: "/repo/with-model.jsonl", want: false},
		{path: "/repo/new.jsonl", want: false},
	}

	for _, testCase := range cases {
		if got := needsModelRescan(prior, testCase.path); got != testCase.want {
			t.Fatalf("needsModelRescan(%q) = %v, want %v", testCase.path, got, testCase.want)
		}
	}
}

func TestDiscoverRescansTranscriptWithoutModelOnce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	folder := filepath.Join(home, ".claude", "projects", "repo")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(folder, "sess-model.jsonl")
	if err := os.WriteFile(path, []byte(modelTestUserLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	prior := map[string]conversation.Record{path: {Model: ""}}

	for pass, want := range []bool{true, false} {
		candidates, err := New().Discover(t.Context(), prior)
		if err != nil || len(candidates) != 1 {
			t.Fatalf("pass %d: candidates = %v, err = %v", pass, candidates, err)
		}

		if candidates[0].MetadataChanged != want {
			t.Errorf("pass %d: rescan = %t, want %t", pass, !want, want)
		}
	}
}
