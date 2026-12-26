package auth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/cli/output"
	"goodkind.io/clyde/internal/config"
)

func testJWT(t *testing.T, exp int64) string {
	t.Helper()
	claims, err := json.Marshal(map[string]int64{"exp": exp})
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}

	return "hdr." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
}

func runAuthTestCmd(
	t *testing.T,
	cfg *config.Config,
	inText string,
	buildSub func(*cli.Factory) *cobra.Command,
	args ...string,
) (string, error) {
	t.Helper()
	var outBuf bytes.Buffer
	var errBuf bytes.Buffer
	factory := &cli.Factory{
		IOStreams: &cli.IOStreams{
			In:  strings.NewReader(inText),
			Out: &outBuf,
			Err: &errBuf,
		},
		Config: func() (*config.Config, error) { return cfg, nil },
	}
	root := &cobra.Command{Use: "clyde"}
	output.PersistentFlag(root)
	authCmd := &cobra.Command{Use: "auth"}
	authCmd.AddCommand(buildSub(factory))
	root.AddCommand(authCmd)
	root.SetArgs(args)

	err := root.ExecuteContext(t.Context())

	return outBuf.String(), err
}

func TestAnthropicProfilesCLI(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stateDir := t.TempDir()
	cfg := config.NewConfigWithDefaults()
	deps := anthropicDeps{stateDir: func() string { return stateDir }}

	exec := func(inText string, args ...string) (string, error) {
		return runAuthTestCmd(
			t,
			cfg,
			inText,
			func(f *cli.Factory) *cobra.Command { return newAnthropicCmd(f, deps) },
			args...,
		)
	}

	for _, invalid := range []string{"", "default", "../bad"} {
		if _, err := exec(
			`{"claudeAiOauth":{"accessToken":"secret"}}`,
			"auth",
			"anthropic",
			"import",
			"--profile",
			invalid,
			"--stdin",
		); err == nil {
			t.Fatalf("import accepted invalid/protected profile %q", invalid)
		}

		if _, err := exec("", "auth", "anthropic", "logout", "--profile", invalid); err == nil {
			t.Fatalf("logout accepted invalid/protected profile %q", invalid)
		}
	}

	if _, err := exec("", "auth", "anthropic", "status", "--profile", "../bad"); err == nil {
		t.Fatal("status accepted invalid profile slug")
	}

	expiresAtMs := time.Now().Add(time.Hour).Truncate(time.Second).UnixMilli()
	payload, err := json.Marshal(map[string]map[string]json.RawMessage{
		"claudeAiOauth": {
			"accessToken":  json.RawMessage(`"anth-secret-access"`),
			"refreshToken": json.RawMessage(`"anth-secret-refresh"`),
			"expiresAt":    json.RawMessage(jsonNumber(t, expiresAtMs)),
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	importOut, err := exec(
		string(payload),
		"auth",
		"anthropic",
		"import",
		"--profile",
		"work",
		"--account-uuid",
		"acct-work-uuid",
		"--stdin",
		"--output-format",
		"json",
	)
	if err != nil {
		t.Fatalf("import work: %v", err)
	}

	if strings.Contains(importOut, "anth-secret-access") ||
		strings.Contains(importOut, "anth-secret-refresh") {
		t.Fatalf("import output leaked secret material: %s", importOut)
	}

	var imported providerImportSummary
	if err := json.Unmarshal([]byte(importOut), &imported); err != nil {
		t.Fatalf("decode import summary: %v", err)
	}

	if imported.Profile != "work" || imported.Source != "clyde:work" ||
		imported.AccountID != "acct-work-uuid" || !imported.HasRefreshToken {
		t.Fatalf("unexpected import summary: %+v", imported)
	}

	statusOut, err := exec(
		"",
		"auth",
		"anthropic",
		"status",
		"--profile",
		"work",
		"--output-format",
		"json",
	)
	if err != nil {
		t.Fatalf("status work: %v", err)
	}

	var status providerStatusSummary
	if err := json.Unmarshal([]byte(statusOut), &status); err != nil {
		t.Fatalf("decode status summary: %v", err)
	}

	if !status.Authenticated || status.Source != "clyde:work" ||
		status.AccountID != "acct-work-uuid" || !status.HasRefreshToken {
		t.Fatalf("unexpected status summary: %+v", status)
	}

	listOut, err := exec("", "auth", "anthropic", "list", "--output-format", "json")
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	var listed providerListSummary
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatalf("decode list summary: %v", err)
	}

	if len(listed.Profiles) != 1 || listed.Profiles[0].Profile != "work" ||
		listed.Profiles[0].AccountID != "acct-work-uuid" {
		t.Fatalf("unexpected list summary: %+v", listed)
	}

	logoutOut, err := exec(
		"",
		"auth",
		"anthropic",
		"logout",
		"--profile",
		"work",
		"--output-format",
		"json",
	)
	if err != nil {
		t.Fatalf("logout work: %v", err)
	}

	var loggedOut logoutSummary
	if err := json.Unmarshal([]byte(logoutOut), &loggedOut); err != nil {
		t.Fatalf("decode logout summary: %v", err)
	}

	if !loggedOut.Removed || loggedOut.Profile != "work" {
		t.Fatalf("unexpected logout summary: %+v", loggedOut)
	}
}

func TestCodexProfilesCLI(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	stateDir := t.TempDir()
	defaultFile := filepath.Join(homeDir, ".codex", "auth.json")
	cfg := config.NewConfigWithDefaults()
	cfg.Adapter.Codex.AuthFile = defaultFile
	deps := codexDeps{stateDir: func() string { return stateDir }}

	exec := func(inText string, args ...string) (string, error) {
		return runAuthTestCmd(
			t,
			cfg,
			inText,
			func(f *cli.Factory) *cobra.Command { return newCodexCmd(f, deps) },
			args...,
		)
	}

	for _, invalid := range []string{"", "default", "../bad"} {
		if _, err := exec(
			`{"tokens":{"access_token":"secret"}}`,
			"auth",
			"codex",
			"import",
			"--profile",
			invalid,
			"--stdin",
		); err == nil {
			t.Fatalf("import accepted invalid/protected profile %q", invalid)
		}

		if _, err := exec("", "auth", "codex", "logout", "--profile", invalid); err == nil {
			t.Fatalf("logout accepted invalid/protected profile %q", invalid)
		}
	}

	if _, err := exec("", "auth", "codex", "status", "--profile", "../bad"); err == nil {
		t.Fatal("status accepted invalid profile slug")
	}

	workToken := testJWT(t, time.Now().Add(time.Hour).Unix())
	sourceFile := filepath.Join(t.TempDir(), "work-auth.json")
	sourcePayload := `{
  "auth_mode": "ChatgptAuthTokens",
  "tokens": {
    "access_token": "` + workToken + `",
    "refresh_token": "codex-secret-refresh",
    "account_id": "acct-work"
  }
}`
	if err := os.WriteFile(sourceFile, []byte(sourcePayload), 0o600); err != nil {
		t.Fatalf("write source file: %v", err)
	}

	importOut, err := exec(
		"",
		"auth",
		"codex",
		"import",
		"--profile",
		"work",
		"--from-file",
		sourceFile,
		"--output-format",
		"json",
	)
	if err != nil {
		t.Fatalf("import work: %v", err)
	}

	if strings.Contains(importOut, workToken) ||
		strings.Contains(importOut, "codex-secret-refresh") {
		t.Fatalf("import output leaked secret material: %s", importOut)
	}

	var imported providerImportSummary
	if err := json.Unmarshal([]byte(importOut), &imported); err != nil {
		t.Fatalf("decode import summary: %v", err)
	}

	if imported.Profile != "work" || imported.AccountID != "acct-work" ||
		!imported.HasRefreshToken {
		t.Fatalf("unexpected import summary: %+v", imported)
	}

	// Missing default file stays unauthenticated and does not inherit work.
	defaultStatusOut, err := exec("", "auth", "codex", "status", "--output-format", "json")
	if err != nil {
		t.Fatalf("default status: %v", err)
	}

	var defaultStatus providerStatusSummary
	if err := json.Unmarshal([]byte(defaultStatusOut), &defaultStatus); err != nil {
		t.Fatalf("decode default status: %v", err)
	}

	if defaultStatus.Authenticated || defaultStatus.Path != defaultFile {
		t.Fatalf("unexpected default status: %+v", defaultStatus)
	}

	workStatusOut, err := exec(
		"",
		"auth",
		"codex",
		"status",
		"--profile",
		"work",
		"--output-format",
		"json",
	)
	if err != nil {
		t.Fatalf("work status: %v", err)
	}

	var workStatus providerStatusSummary
	if err := json.Unmarshal([]byte(workStatusOut), &workStatus); err != nil {
		t.Fatalf("decode work status: %v", err)
	}

	if !workStatus.Authenticated || workStatus.AccountID != "acct-work" ||
		workStatus.Source != "clyde:work" {
		t.Fatalf("unexpected work status: %+v", workStatus)
	}

	listOut, err := exec("", "auth", "codex", "list", "--output-format", "json")
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	var listed providerListSummary
	if err := json.Unmarshal([]byte(listOut), &listed); err != nil {
		t.Fatalf("decode list summary: %v", err)
	}

	if len(listed.Profiles) != 1 || listed.Profiles[0].Profile != "work" ||
		listed.Profiles[0].AccountID != "acct-work" {
		t.Fatalf("unexpected list summary: %+v", listed)
	}

	logoutOut, err := exec(
		"",
		"auth",
		"codex",
		"logout",
		"--profile",
		"work",
		"--output-format",
		"json",
	)
	if err != nil {
		t.Fatalf("logout work: %v", err)
	}

	var loggedOut logoutSummary
	if err := json.Unmarshal([]byte(logoutOut), &loggedOut); err != nil {
		t.Fatalf("decode logout summary: %v", err)
	}

	if !loggedOut.Removed || loggedOut.Profile != "work" {
		t.Fatalf("unexpected logout summary: %+v", loggedOut)
	}
}

func jsonNumber(t *testing.T, value int64) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal number: %v", err)
	}

	return string(encoded)
}
