package geministore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/transcript"
)

func TestSplitUserPromptContentPreservesQuotesAndApprovalComments(t *testing.T) {
	t.Parallel()

	tally := &transcript.HarnessStrips{Injected: 0, System: 0}
	quoted := "<USER_REQUEST>\nExplain <USER_REQUEST> and <SKILL> tags\n</USER_REQUEST>\n" +
		"<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-06\n</ADDITIONAL_METADATA>\n" +
		"<USER_SETTINGS_CHANGE>\nChanged model\n</USER_SETTINGS_CHANGE>"

	got := SplitUserPromptContent(quoted, false, tally)
	if got != "Explain <USER_REQUEST> and <SKILL> tags" {
		t.Fatalf("SplitUserPromptContent() = %q", got)
	}

	if tally.Injected != 1 {
		t.Fatalf("tally.Injected = %d, want 1", tally.Injected)
	}

	approval := "Comments on artifact URI: file:///tmp/plan.md\n\nThe user has approved this document.\n\n" +
		"<USER_REQUEST>\n\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nlocal time\n</ADDITIONAL_METADATA>"
	gotApproval := SplitUserPromptContent(approval, false, nil)
	if !strings.Contains(gotApproval, "The user has approved this document.") {
		t.Fatalf("approval comment dropped: %q", gotApproval)
	}

	included := SplitUserPromptContent(quoted, true, nil)
	if !strings.Contains(included, "<ADDITIONAL_METADATA>") {
		t.Fatalf("IncludeInjected=true dropped metadata: %q", included)
	}
}

func TestStreamBrainTranscriptHandlesOverviewAndCompaction(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "overview.txt")
	lines := strings.Join(
		[]string{
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-04-25T21:45:37Z","content":"<USER_REQUEST>\ncheck version\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\ntime\n</ADDITIONAL_METADATA>"}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-04-25T21:45:38Z","model":"gemini-3.1-pro","tool_calls":[{"name":"run_command","args":{"CommandLine":"\"gemini --version\""}}]}`,
			`{"step_index":2,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE","created_at":"2026-04-25T21:46:00Z","input_tokens":500,"cache_read_tokens":200,"output_tokens":50,"content":"<summary>saved context</summary>"}`,
		},
		"\n",
	)
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatalf("write overview.txt: %v", err)
	}

	var collected []transcript.Message

	for msg, err := range StreamBrainTranscript(
		path,
		dir,
		LoadOptions{
			IncludeSystemPrompts:  false,
			IncludeSystemMessages: false,
			IncludeToolOutputs:    false,
			IncludeInjected:       false,
			HarnessTally:          nil,
		},
	) {
		if err != nil {
			t.Fatalf("StreamBrainTranscript() err = %v", err)
		}

		collected = append(collected, msg)
	}

	if len(collected) != 3 {
		t.Fatalf("len(collected) = %d, want 3", len(collected))
	}

	if collected[1].Tools[0].Display != "gemini --version" ||
		collected[1].Tools[0].DisplayLang != "bash" {
		t.Fatalf("overview tool display = %#v", collected[1].Tools[0])
	}

	if collected[2].Compaction == nil || collected[2].Compaction.PreTokens != 700 {
		t.Fatalf("checkpoint compaction = %#v", collected[2].Compaction)
	}
}
