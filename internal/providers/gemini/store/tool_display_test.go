package geministore

import (
	"encoding/json"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/transcript"
)

func TestToolDisplayTextHandlesAntigravityOverviewAndMCP(t *testing.T) {
	t.Parallel()

	display, lang := ToolDisplayText(
		"run_command",
		transcript.ToolInputJSON{Raw: json.RawMessage(`{"CommandLine":"go test ./..."}`)},
	)
	if display != "go test ./..." || lang != "bash" {
		t.Fatalf("run_command = (%q, %q), want (go test ./..., bash)", display, lang)
	}

	overviewDisplay, overviewLang := ToolDisplayText(
		"run_command",
		transcript.ToolInputJSON{Raw: json.RawMessage(`{"CommandLine":"\"gemini --version\""}`)},
	)
	if overviewDisplay != "gemini --version" || overviewLang != "bash" {
		t.Fatalf("overview run_command = (%q, %q)", overviewDisplay, overviewLang)
	}

	askDisplay, _ := ToolDisplayText(
		"ask_question",
		transcript.ToolInputJSON{
			Raw: json.RawMessage(
				`{"questions":[{"question":"Pick mode?","options":["Native","Subagent"]}]}`,
			),
		},
	)
	if !strings.Contains(askDisplay, "Pick mode?") || !strings.Contains(askDisplay, "Native") {
		t.Fatalf("ask_question display = %q", askDisplay)
	}

	mcpRaw := `{"custom_arg":"value"}`
	mcpDisplay, _ := ToolDisplayText(
		"mcp_clyde_search",
		transcript.ToolInputJSON{Raw: json.RawMessage(mcpRaw)},
	)
	if mcpDisplay != mcpRaw {
		t.Fatalf("mcp display = %q, want %q", mcpDisplay, mcpRaw)
	}
}
