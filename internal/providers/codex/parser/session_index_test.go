package parser

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/conversation"
	codexstore "goodkind.io/clyde/internal/providers/codex/store"
)

const (
	firstRolloutID  = "019de9aa-3a00-7010-bd9f-a6ee71559357"
	secondRolloutID = "019de9bb-3a00-7010-bd9f-a6ee71559357"
)

func writeIndexedRollout(t *testing.T, home string, threadID string) {
	t.Helper()

	dir := filepath.Join(home, "sessions", "2026", "05", "02")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create rollout directory: %v", err)
	}

	body := fmt.Sprintf(
		`{"timestamp":"2026-05-02T17:09:04.407Z","type":"session_meta","payload":`+
			`{"id":%q,"timestamp":"2026-05-02T17:09:00.555Z","cwd":"/repo",`+
			`"originator":"codex-tui","cli_version":"0.128.0","source":"cli",`+
			`"model_provider":"openai"}}`+"\n",
		threadID,
	)

	path := filepath.Join(dir, "rollout-2026-05-02T10-09-00-"+threadID+".jsonl")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write rollout: %v", err)
	}
}

func writeSessionIndex(t *testing.T, path string, body string, changed time.Time) {
	t.Helper()

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write session index: %v", err)
	}

	if err := os.Chtimes(path, changed, changed); err != nil {
		t.Fatalf("set session index time: %v", err)
	}
}

func sessionIndexLine(threadID string, name string) string {
	return fmt.Sprintf(`{"id":%q,"thread_name":%q}`+"\n", threadID, name)
}

type codexDiscovery struct {
	Candidates []conversation.ScanCandidate
	Records    []conversation.Record
}

func discoverCodex(
	t *testing.T,
	parser *Parser,
	prior map[string]conversation.Record,
) codexDiscovery {
	t.Helper()

	candidates, err := parser.Discover(t.Context(), prior)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}

	result := codexDiscovery{Candidates: candidates, Records: nil}

	for _, candidate := range candidates {
		record, ok := parser.ScanRecord(candidate.Path, candidate.Stamp)
		if !ok {
			t.Fatalf("ScanRecord(%q) returned ok=false", candidate.Path)
		}

		result.Records = append(result.Records, record)
	}

	return result
}

func TestDiscoverReadsTheSessionIndexAgainOnlyAfterAChange(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	writeIndexedRollout(t, home, firstRolloutID)
	writeIndexedRollout(t, home, secondRolloutID)

	indexPath := filepath.Join(home, "session_index.jsonl")
	changed := time.Date(2026, time.May, 2, 12, 0, 0, 0, time.UTC)

	reads := 0
	parser := New()
	parser.readIndex = func(ctx context.Context, path string) (codexstore.SessionIndex, error) {
		reads++

		return codexstore.ReadSessionIndex(ctx, path)
	}

	var prior map[string]conversation.Record

	assertDiscovery := func(step string, wantReads int, wantTitles ...string) {
		t.Helper()

		reads = 0
		got := discoverCodex(t, parser, prior)
		if reads != wantReads {
			t.Fatalf("%s: session index reads = %d, want %d", step, reads, wantReads)
		}

		if want := discoverCodex(t, New(), prior); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: discovery = %+v, want the result of a new parser %+v", step, got, want)
		}

		titles := make([]string, 0, len(got.Records))
		prior = make(map[string]conversation.Record, len(got.Records))

		for _, record := range got.Records {
			titles = append(titles, record.Title)
			prior[record.ArtifactPath] = record
		}

		if !reflect.DeepEqual(titles, wantTitles) {
			t.Fatalf("%s: titles = %q, want %q", step, titles, wantTitles)
		}
	}

	assertDiscovery("missing index", 1, firstRolloutID, secondRolloutID)

	// The last row of a thread wins. A row without a name does not count.
	body := sessionIndexLine(firstRolloutID, "old") +
		sessionIndexLine(firstRolloutID, " Alpha ") +
		sessionIndexLine(firstRolloutID, " ") +
		"not json\n"
	writeSessionIndex(t, indexPath, body, changed)
	assertDiscovery("new index", 1, "Alpha", secondRolloutID)
	assertDiscovery("unchanged index", 0, "Alpha", secondRolloutID)

	body += sessionIndexLine(secondRolloutID, "Beta")
	writeSessionIndex(t, indexPath, body, changed)
	assertDiscovery("size change", 1, "Alpha", "Beta")

	body = strings.Replace(body, "Beta", "Zeta", 1)
	writeSessionIndex(t, indexPath, body, changed.Add(time.Second))
	assertDiscovery("time change", 1, "Alpha", "Zeta")

	if err := os.Remove(indexPath); err != nil {
		t.Fatalf("remove session index: %v", err)
	}

	assertDiscovery("removed index", 1, firstRolloutID, secondRolloutID)
}
