package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/clitransport"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
)

func TestIngestionKeepsClientAndDirectChatsOutsideWorkerStorage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	for _, name := range []string{
		"CLYDE_CURSOR_DATA_DIRS",
		"CLYDE_CURSOR_PROJECTS_DIRS",
		"CLYDE_GEMINI_HOME",
		"CODEX_HOME",
		"CODEX_SQLITE_HOME",
		"CLYDE_ZED_DATA_DIRS",
		"CLAUDE_CONFIG_DIR",
		"COPILOT_HOME",
		"XDG_CACHE_HOME",
		"XDG_STATE_HOME",
		"XDG_RUNTIME_DIR",
	} {
		t.Setenv(name, filepath.Join(home, name))
	}

	storage, err := clitransport.NewStorage()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := storage.Close(); err != nil {
			t.Error(err)
		}
	})
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const original = "11111111-1111-4111-8111-111111111111"
	write(
		filepath.Join(
			os.Getenv("CLYDE_CURSOR_PROJECTS_DIRS"),
			"project",
			"agent-transcripts",
			original,
			original+".jsonl",
		),
		`{"role":"user","message":{"content":[{"type":"text","text":"review the change"}]}}`,
	)

	writeChats := func(agy, codex, marker string) {
		t.Helper()
		const prefix = "019de9aa-3a00-7010-bd9f-a6ee7155935"
		id := prefix + marker
		write(
			filepath.Join(agy, "brain", id, ".system_generated", "logs", "transcript_full.jsonl"),
			`{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-05T10:00:00Z","content":"<USER_REQUEST>review the change</USER_REQUEST>"}`,
		)
		write(
			filepath.Join(
				codex,
				"sessions",
				"2026",
				"12",
				"05",
				"rollout-2026-12-05T10-00-00-"+id+".jsonl",
			),
			strings.Join(
				[]string{
					`{"timestamp":"2026-12-05T10:00:00Z","type":"session_meta","payload":{"id":"` + id + `","cwd":"/repo","source":"cli"}}`,
					`{"timestamp":"2026-12-05T10:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"review the change"}]}}`,
				},
				"\n",
			),
		)
	}
	writeChats(
		filepath.Join(os.Getenv("CLYDE_GEMINI_HOME"), "antigravity-cli"),
		os.Getenv("CODEX_HOME"),
		"7",
	)
	writeChats(storage.Path(), storage.Path(), "8")

	idx := conversation.NewIndex(
		newConversationRegistry(),
		config.NewConfigWithDefaults().Conversation,
	)
	if err := idx.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	records, err := idx.ListWithStamps(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	const direct = "019de9aa-3a00-7010-bd9f-a6ee71559357"
	counts := make(map[string]int)

	for _, record := range records {
		counts[record.Record.ID]++
	}

	if len(records) != 3 || counts["cursor:"+original] != 1 || counts["gemini:"+direct] != 1 ||
		counts["codex:"+direct] != 1 {
		t.Fatalf("expected one client chat and two direct chats, got %v", counts)
	}
}
