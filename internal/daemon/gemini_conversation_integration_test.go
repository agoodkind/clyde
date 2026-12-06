package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/providerid"
	geministore "goodkind.io/clyde/internal/providers/gemini/store"
)

func TestGeminiConversationIndexIntegration(t *testing.T) {
	isolatedHome := t.TempDir()
	geminiHome := filepath.Join(isolatedHome, ".gemini")
	t.Setenv("HOME", isolatedHome)
	t.Setenv(geministore.EnvGeminiHome, geminiHome)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(isolatedHome, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(isolatedHome, ".codex"))
	t.Setenv("CLYDE_CURSOR_DATA_DIRS", filepath.Join(isolatedHome, "cursor"))
	t.Setenv("CLYDE_ZED_DATA_DIRS", filepath.Join(isolatedHome, "zed"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(isolatedHome, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(isolatedHome, "state"))

	const convUUID = "77777777-7777-4777-8777-777777777777"

	logPath := filepath.Join(
		geminiHome,
		"antigravity-cli",
		"brain",
		convUUID,
		".system_generated",
		"logs",
		"transcript_full.jsonl",
	)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o750); err != nil {
		t.Fatalf("mkdir brain logs: %v", err)
	}

	content := `{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-05T10:00:00Z","content":"<USER_REQUEST>Investigate nebula deployment timeout</USER_REQUEST><ADDITIONAL_METADATA>cwd=/tmp</ADDITIONAL_METADATA>"}` + "\n" +
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-05T10:00:05Z","model":"gemini-4-neon","content":"Checked nebula deployment logs and found a stalled health probe."}` + "\n"
	if err := os.WriteFile(logPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write transcript_full.jsonl: %v", err)
	}

	idx := conversation.NewIndex(
		newConversationRegistry(),
		config.NewConfigWithDefaults().Conversation,
	)
	if err := idx.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh returned error: %v", err)
	}

	record, err := idx.Resolve(context.Background(), "gemini:"+convUUID)
	if err != nil {
		t.Fatalf("Resolve(gemini:%s) returned error: %v", convUUID, err)
	}

	if record.Provider != providerid.ProviderGemini {
		t.Fatalf("record.Provider = %v, want ProviderGemini", record.Provider)
	}

	if record.Model != "gemini-4-neon" {
		t.Fatalf("record.Model = %q, want gemini-4-neon", record.Model)
	}

	providerFilter, ok := providerid.Parse("agy")
	if !ok || providerFilter != providerid.ProviderGemini {
		t.Fatalf("Parse(agy) = (%v, %v), want (ProviderGemini, true)", providerFilter, ok)
	}

	exported, err := idx.Export(
		record,
		conversation.ExportOptions{
			Format:       conversation.ExportFormatMarkdown,
			HistoryStart: 0,
			LastN:        0,
			MaxLines:     0,
			MaxTokens:    "",
			TokenModel:   "",
			Whitespace:   conversation.WhitespacePreserve,
			Content:      conversation.NewContentKindSet(conversation.ContentKindChat),
			Compaction: conversation.CompactionExportOptions{
				IncludeSelector: "",
				FullHistory:     true,
			},
		},
	)
	if err != nil {
		t.Fatalf("Export returned error: %v", err)
	}

	body := string(exported)
	if !strings.Contains(body, "Investigate nebula deployment timeout") ||
		strings.Contains(body, "ADDITIONAL_METADATA") {
		t.Fatalf("unexpected exported body: %s", body)
	}

	protected, err := resetProtectedDirectories(
		context.Background(),
		config.NewConfigWithDefaults(),
	)
	if err != nil {
		t.Fatalf("resetProtectedDirectories returned error: %v", err)
	}

	if !slices.Contains(protected, filepath.Clean(geminiHome)) {
		t.Fatalf("protected directories %v missing %q", protected, geminiHome)
	}
}
