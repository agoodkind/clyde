package localbackendcli_test

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"goodkind.io/clyde/internal/testcli"
)

const (
	sandboxRootBannerPrefix = "root:"
	sandboxStartTimeout     = 30 * time.Second
	sandboxStopTimeout      = 30 * time.Second
	mcpExitSession          = "019e0000-3a00-7010-bd9f-a6ee71559106"
	mcpExitBudget           = 4 * time.Second
)

func TestMain(m *testing.M) {
	code := m.Run()
	if err := testcli.Cleanup(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}

	os.Exit(code)
}

func buildClydeCLI(t *testing.T) string {
	t.Helper()

	return testcli.Binary(t)
}

// TestMCPServeExitsPromptlyAfterStdinCloses runs one clyde_export_transcript
// call in a new clyde mcp serve process, then closes the process's standard
// input. It checks that the call and process exit finish within mcpExitBudget,
// which is less than the drain limit of five seconds.
func TestMCPServeExitsPromptlyAfterStdinCloses(t *testing.T) {
	binaryPath := buildClydeCLI(t)
	home := t.TempDir()
	item := codexProbeInjectedItem(t, codexProbeResponse)
	installLocalProofTranscript(
		t,
		codexProbeRolloutPath(home, mcpExitSession),
		codexProbeRollout(t, mcpExitSession, item),
	)
	settingsPath := writeSandboxSemanticSettings(t, "")
	sandboxDaemon := startLocalProofDaemon(t, binaryPath, home, "--semantic-settings", settingsPath)
	waitForInjectedProbeMCP(t, sandboxDaemon.environment, codexProbeProvider, mcpExitSession)

	export := injectedProbeExport{
		name:      "chat",
		provider:  codexProbeProvider,
		session:   mcpExitSession,
		only:      injectedProbeChatOnly,
		maxTokens: "",
		output:    "",
		lastN:     injectedProbeLastN,
	}
	started := time.Now()
	response, err := callInjectedProbeMCPStdio(binaryPath, sandboxDaemon.environment, export)
	if err != nil || response.Error != nil || response.Result == nil || response.Result.IsError {
		t.Fatalf("clyde_export_transcript over stdio: %+v, %v", response, err)
	}

	if elapsed := time.Since(started); elapsed >= mcpExitBudget {
		t.Errorf(
			"The clyde mcp serve call and process exit took %s, longer than the budget of %s.",
			elapsed,
			mcpExitBudget,
		)
	}
}

func environmentWith(overrides ...string) []string {
	overrideKeys := make(map[string]bool, len(overrides))
	for _, override := range overrides {
		key, _, found := strings.Cut(override, "=")
		if found {
			overrideKeys[key] = true
		}
	}

	environment := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		key, _, found := strings.Cut(entry, "=")
		if found && overrideKeys[key] {
			continue
		}

		environment = append(environment, entry)
	}

	return append(environment, overrides...)
}
