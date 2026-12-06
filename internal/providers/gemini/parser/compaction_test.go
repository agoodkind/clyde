package parser

import (
	"path/filepath"
	"testing"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/transcript"
)

func TestCheckpointCompactionSegments(t *testing.T) {
	t.Parallel()

	brainDir := filepath.Join(t.TempDir(), "brain", "66666666-6666-4666-8666-666666666666")
	logPath := filepath.Join(brainDir, ".system_generated", "logs", "transcript_full.jsonl")
	writeTestFile(
		t,
		logPath,
		`{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-05T10:00:00Z","content":"First segment prompt"}`+"\n"+
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-05T10:00:05Z","content":"First segment reply"}`+"\n"+
			`{"step_index":2,"type":"CHECKPOINT","created_at":"2026-12-05T10:01:00Z","input_tokens":80000,"cache_read_tokens":20000,"output_tokens":1200,"content":"Summary of first segment."}`+"\n"+
			`{"step_index":3,"type":"USER_INPUT","created_at":"2026-12-05T10:02:00Z","content":"Second segment prompt"}`+"\n"+
			`{"step_index":4,"type":"PLANNER_RESPONSE","created_at":"2026-12-05T10:02:05Z","content":"Second segment reply"}`+"\n",
	)

	geminiParser := New()
	messages := collectStreamedMessages(t, geminiParser, logPath)
	if len(messages) != 5 {
		t.Fatalf("len(messages) = %d, want 5", len(messages))
	}

	checkpoint := messages[2]
	if checkpoint.Compaction == nil {
		t.Fatal("expected Compaction metadata on CHECKPOINT message")
	}

	if checkpoint.Compaction.Kind != transcript.CompactionKindSummary {
		t.Fatalf("Compaction.Kind = %v, want summary", checkpoint.Compaction.Kind)
	}

	if checkpoint.Compaction.PreTokens != 100000 || checkpoint.Compaction.PostTokens != 1200 {
		t.Fatalf(
			"Compaction tokens = (%d, %d), want (100000, 1200)",
			checkpoint.Compaction.PreTokens,
			checkpoint.Compaction.PostTokens,
		)
	}

	segments := conversation.CompactionSegments(messages)
	if len(segments) != 2 {
		t.Fatalf("len(segments) = %d, want 2", len(segments))
	}
}
