package auth

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/cli/output"
	"goodkind.io/clyde/internal/config"
)

func newLoopbackHTTPServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}

	server := httptest.NewUnstartedServer(handler)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	return server
}

func TestAntigravityLoginStatusAndLogoutCLI(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	stateDir := t.TempDir()
	fixedNow := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

	server := newLoopbackHTTPServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/token":
				_, _ = w.Write(
					[]byte(
						`{"access_token":"cli-access","refresh_token":"cli-refresh","token_type":"Bearer","expires_in":3600}`,
					),
				)
			case "/userinfo":
				_, _ = w.Write([]byte(`{"email":"cli@example.com"}`))
			case "/v1internal:loadCodeAssist":
				_, _ = w.Write(
					[]byte(
						`{"cloudaicompanionProject":"cli-project","currentTier":{"id":"standard-tier"}}`,
					),
				)
			default:
				t.Fatalf("unexpected path %q", r.URL.Path)
			}
		}),
	)

	cfg := config.NewConfigWithDefaults()
	cfg.Adapter.Antigravity.BaseURL = server.URL
	cfg.Adapter.Antigravity.ClientID = "fixture-client-id"
	cfg.Adapter.Antigravity.ClientSecret = "fixture-client-secret"

	deps := antigravityDeps{
		stateDir:         func() string { return stateDir },
		platform:         "linux",
		httpClient:       server.Client(),
		authEndpoint:     "https://accounts.google.com/o/oauth2/v2/auth",
		tokenEndpoint:    server.URL + "/token",
		userInfoEndpoint: server.URL + "/userinfo",
		now:              func() time.Time { return fixedNow },
	}

	runCLI := func(inText string, args ...string) (string, string) {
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
		authCmd.AddCommand(newAntigravityCmd(factory, deps))
		root.AddCommand(authCmd)
		root.SetArgs(args)
		if err := root.ExecuteContext(t.Context()); err != nil {
			t.Fatalf("execute %v: %v (stderr=%s)", args, err, errBuf.String())
		}

		return outBuf.String(), errBuf.String()
	}

	statusBeforeJSON, _ := runCLI("", "auth", "antigravity", "status", "--output-format", "json")
	var before statusSummary
	if err := json.Unmarshal([]byte(statusBeforeJSON), &before); err != nil {
		t.Fatalf("decode status before: %v", err)
	}

	if before.Authenticated || !before.OAuthClientConfigured {
		t.Fatalf("unexpected status before login: %+v", before)
	}

	loginOut, _ := runCLI(
		"manual-code-123\n",
		"auth",
		"antigravity",
		"login",
		"--no-browser",
		"--output-format",
		"json",
	)
	var loggedIn loginSummary
	if err := json.Unmarshal([]byte(loginOut), &loggedIn); err != nil {
		t.Fatalf("decode login summary: %v", err)
	}

	if loggedIn.Email != "cli@example.com" || loggedIn.ProjectID != "cli-project" {
		t.Fatalf("unexpected login summary: %+v", loggedIn)
	}

	if strings.Contains(loginOut, "cli-access") || strings.Contains(loginOut, "cli-refresh") {
		t.Fatalf("login output leaked token material: %s", loginOut)
	}

	statusAfterJSON, _ := runCLI("", "auth", "antigravity", "status", "--output-format", "json")
	var after statusSummary
	if err := json.Unmarshal([]byte(statusAfterJSON), &after); err != nil {
		t.Fatalf("decode status after: %v", err)
	}

	if !after.Authenticated || after.Source != "clyde" ||
		after.Email != "cli@example.com" || after.ProjectID != "cli-project" ||
		!after.HasRefreshToken {
		t.Fatalf("unexpected status after login: %+v", after)
	}

	logoutOut, _ := runCLI("", "auth", "antigravity", "logout", "--output-format", "json")
	var loggedOut logoutSummary
	if err := json.Unmarshal([]byte(logoutOut), &loggedOut); err != nil {
		t.Fatalf("decode logout summary: %v", err)
	}

	if !loggedOut.Removed {
		t.Fatalf("expected logout to remove managed token: %+v", loggedOut)
	}
}
