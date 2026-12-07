package daemon_test

import (
	"strings"
	"testing"

	"goodkind.io/clyde/internal/daemon"
	testcommand "goodkind.io/clyde/internal/testcli/command"
)

func TestConversationSearchCommandSurfacesEmbeddingRefusal(t *testing.T) {
	daemon.CheckSearchCommandEmbeddingRefusal(t, testcommand.Run)
}

func TestDaemonStatusCommandReadsPassiveRuntime(t *testing.T) {
	daemon.CheckStatusCommandReadsPassiveRuntime(t, testcommand.Run)
}

func TestConversationSearchCommandWithoutInputPrintsHelp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	helpBytes, err := testcommand.Run(t.Context(), "conversation", "search")
	helpOutput := string(helpBytes)
	if err != nil {
		t.Fatalf("conversation search without input and without a daemon: %v\n%s", err, helpOutput)
	}

	for _, expected := range []string{
		"Usage:",
		"clyde conversation search [CONVERSATION_ID]",
		"--query",
	} {
		if !strings.Contains(helpOutput, expected) {
			t.Fatalf("conversation search help missing %q:\n%s", expected, helpOutput)
		}
	}

	if strings.Contains(helpOutput, "total_matched:") {
		t.Fatalf("conversation search without input listed conversations:\n%s", helpOutput)
	}

	daemon.StartBrowseFixture(t)
	browseBytes, err := testcommand.Run(t.Context(), "conversation", "search", "--limit", "20")
	browseOutput := string(browseBytes)
	if err != nil {
		t.Fatalf("conversation search --limit 20: %v\n%s", err, browseOutput)
	}

	for _, expected := range []string{"total_matched:", "limit: 20"} {
		if !strings.Contains(browseOutput, expected) {
			t.Fatalf(
				"conversation search --limit 20 output missing %q:\n%s",
				expected,
				browseOutput,
			)
		}
	}

	if strings.Contains(browseOutput, "Usage:") {
		t.Fatalf("conversation search --limit 20 printed help:\n%s", browseOutput)
	}
}
