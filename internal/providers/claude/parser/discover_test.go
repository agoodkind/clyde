package parser

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestRepeatedDiscoverMatchesANewParser(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	project := filepath.Join(home, ".claude", "projects", "project")
	subagents := filepath.Join(project, "session", "subagents")

	write := func(path string, body string) {
		t.Helper()

		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("create transcript directory: %v", err)
		}

		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write transcript: %v", err)
		}

		// An old directory time permits reuse of the listing in the next call.
		settled := time.Now().Add(-time.Hour)
		if err := os.Chtimes(filepath.Dir(path), settled, settled); err != nil {
			t.Fatalf("set transcript directory time: %v", err)
		}
	}

	parser := New()
	assertCandidates := func(step string, want int) {
		t.Helper()

		got, err := parser.Discover(t.Context(), nil)
		if err != nil {
			t.Fatalf("%s: Discover returned error: %v", step, err)
		}

		fresh, err := New().Discover(t.Context(), nil)
		if err != nil {
			t.Fatalf("%s: Discover of a new parser returned error: %v", step, err)
		}

		if len(got) != want || !reflect.DeepEqual(got, fresh) {
			t.Fatalf("%s: candidates = %+v, want %d equal to %+v", step, got, want, fresh)
		}
	}

	assertCandidates("missing root", 0)

	write(filepath.Join(project, "session.jsonl"), "{}\n")
	write(filepath.Join(project, "notes.txt"), "ignored")
	write(filepath.Join(subagents, "agent-one.jsonl"), "{}\n")
	assertCandidates("first transcripts", 2)
	assertCandidates("unchanged transcripts", 2)

	write(filepath.Join(project, "session.jsonl"), "{}\n{}\n")
	assertCandidates("append", 2)

	write(filepath.Join(subagents, "agent-two.jsonl"), "{}\n")
	assertCandidates("new transcript", 3)

	if err := os.Remove(filepath.Join(project, "session.jsonl")); err != nil {
		t.Fatalf("remove transcript: %v", err)
	}

	assertCandidates("removed transcript", 2)
}
