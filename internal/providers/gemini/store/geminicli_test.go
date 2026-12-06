package geministore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/transcript"
)

func TestStreamGeminiCLISessionDeduplicatesUpdatedTurnIDs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	projectDir := filepath.Join(root, "tmp", "myproj")
	chatsDir := filepath.Join(projectDir, "chats")
	if err := os.MkdirAll(chatsDir, 0o755); err != nil {
		t.Fatalf("mkdir chats: %v", err)
	}

	if err := os.WriteFile(
		filepath.Join(projectDir, ".project_root"),
		[]byte("/Users/alice/Sites/myproj"),
		0o600,
	); err != nil {
		t.Fatalf("write .project_root: %v", err)
	}

	sessionPath := filepath.Join(chatsDir, "session-2026-04-28T01-28-d86c370c.jsonl")
	lines := strings.Join(
		[]string{
			`{"sessionId":"d86c370c-c14f-4178-b581-15f2ea1f93bc","startTime":"2026-04-28T01:28:19Z","lastUpdated":"2026-04-28T01:28:19Z","kind":"main"}`,
			`{"id":"u1","timestamp":"2026-04-28T01:28:20Z","type":"user","content":[{"text":"check env"}]}`,
			`{"$set":{"lastUpdated":"2026-04-28T01:28:20Z"}}`,
			`{"id":"m1","timestamp":"2026-04-28T01:28:23Z","type":"gemini","content":"Running command.","thoughts":[{"subject":"Plan","description":"Call shell"}],"model":"gemini-3-flash-preview"}`,
			`{"id":"m1","timestamp":"2026-04-28T01:28:23Z","type":"gemini","content":"Running command.","thoughts":[{"subject":"Plan","description":"Call shell"}],"model":"gemini-3-flash-preview","toolCalls":[{"id":"call_1","name":"run_shell_command","args":{"command":"env"},"status":"success","result":[{"functionResponse":{"id":"call_1","name":"run_shell_command","response":{"output":"GEMINI_CLI=1"}}}]}]}`,
			`{"id":"i1","timestamp":"2026-04-28T01:28:24Z","type":"info","content":"auth info"}`,
		},
		"\n",
	)
	if err := os.WriteFile(sessionPath, []byte(lines), 0o600); err != nil {
		t.Fatalf("write session jsonl: %v", err)
	}

	header, err := ReadGeminiCLISessionHeader(sessionPath)
	if err != nil {
		t.Fatalf("ReadGeminiCLISessionHeader() err = %v", err)
	}

	if header.SessionID != "d86c370c-c14f-4178-b581-15f2ea1f93bc" ||
		header.WorkspaceRoot != "/Users/alice/Sites/myproj" ||
		header.Model != "gemini-3-flash-preview" {
		t.Fatalf("header = %#v", header)
	}

	tally := &transcript.HarnessStrips{Injected: 0, System: 0}
	var messages []transcript.Message

	for msg, streamErr := range StreamGeminiCLISession(
		sessionPath,
		LoadOptions{
			IncludeSystemPrompts:  false,
			IncludeSystemMessages: false,
			IncludeToolOutputs:    true,
			IncludeInjected:       false,
			HarnessTally:          tally,
		},
	) {
		if streamErr != nil {
			t.Fatalf("StreamGeminiCLISession() err = %v", streamErr)
		}

		messages = append(messages, msg)
	}

	if len(messages) != 2 {
		t.Fatalf("len(messages) = %d, want 2 (deduplicated m1, excluded info)", len(messages))
	}

	if tally.System != 1 {
		t.Fatalf("tally.System = %d, want 1", tally.System)
	}

	if len(messages[1].Tools) != 1 || messages[1].Tools[0].Output != "GEMINI_CLI=1" ||
		messages[1].Tools[0].Display != "env" {
		t.Fatalf("messages[1].Tools = %#v", messages[1].Tools)
	}
}
