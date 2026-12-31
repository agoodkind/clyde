package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"

	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/cli/output"
	"goodkind.io/clyde/internal/config"
)

const (
	firstLink     = "https://accounts.google.com/verify/first"
	freshLink     = "https://accounts.google.com/verify/fresh"
	pendingTier   = `{"ineligibleTiers":[{"reasonCode":"VALIDATION_REQUIRED","validationUrl":"` + firstLink + `"}]}`
	activeProject = `{"currentTier":{"id":"standard-tier"},"cloudaicompanionProject":"verified"}`
)

func verificationLogin(
	t *testing.T,
	ctx context.Context,
	dir string,
	input string,
	open func(context.Context, string) error,
	check http.HandlerFunc,
) (loginSummary, string, error) {
	t.Helper()
	var exchanges atomic.Int32
	server := newLoopbackHTTPServer(
		t,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/token":
				if exchanges.Add(1) != 1 {
					t.Error("Clyde exchanged a second code")
				}

				_, _ = io.WriteString(
					w,
					`{"access_token":"fixture","refresh_token":"fixture-refresh","token_type":"Bearer","expires_in":3600}`,
				)
			case "/userinfo":
				_, _ = io.WriteString(w, `{"email":"fixture@example.com"}`)
			case "/v1internal:loadCodeAssist":
				check(w, r)
			default:
				t.Errorf("unexpected onboarding request %s", r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
			}
		}),
	)
	cfg := config.NewConfigWithDefaults()
	cfg.Adapter.Antigravity.BaseURL = server.URL
	cfg.Adapter.Antigravity.ClientID = "fixture-id"
	cfg.Adapter.Antigravity.ClientSecret = "fixture-secret"
	cfg.Adapter.Antigravity.ClientVersion = "1.0.0"
	deps := antigravityDeps{
		stateDir:         func() string { return dir },
		httpClient:       server.Client(),
		tokenEndpoint:    server.URL + "/token",
		userInfoEndpoint: server.URL + "/userinfo",
		openBrowser:      open,
	}
	var out, prompts bytes.Buffer
	factory := &cli.Factory{
		IOStreams: &cli.IOStreams{In: strings.NewReader(input), Out: &out, Err: &prompts},
		Config:    func() (*config.Config, error) { return cfg, nil },
	}
	args := []string{"antigravity", "login", "--profile", "work", "--output-format", "json"}
	if open == nil {
		args = append(args, "--no-browser")
		deps.openBrowser = func(context.Context, string) error {
			t.Fatal("manual login launched a browser")

			return nil
		}
	} else {
		args = append(args, "--callback-port", "0")
	}

	cmd := &cobra.Command{Use: "auth", SilenceUsage: true, SilenceErrors: true}
	output.PersistentFlag(cmd)
	cmd.AddCommand(newAntigravityCmd(factory, deps))
	cmd.SetArgs(args)
	var result loginSummary
	if err := cmd.ExecuteContext(ctx); err != nil {
		return result, prompts.String(), err
	}

	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}

	return result, prompts.String(), nil
}

func TestAntigravityVerificationManualRetry(t *testing.T) {
	dir := t.TempDir()
	var checks atomic.Int32
	result, prompts, err := verificationLogin(
		t,
		t.Context(),
		dir,
		"manual-code\n\n",
		nil,
		func(w http.ResponseWriter, _ *http.Request) {
			if checks.Add(1) == 1 {
				_, _ = io.WriteString(w, pendingTier)

				return
			}

			_, _ = io.WriteString(w, activeProject)
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if result.ProjectID != "verified" || !strings.Contains(prompts, firstLink) {
		t.Fatal("manual verification did not complete")
	}

	saved, err := os.ReadFile(result.Path)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, body string
		status     int
		input      string
	}{
		{"closed input", pendingTier, 200, "code\n"},
		{
			"untrusted link",
			strings.Replace(pendingTier, "accounts.google.com", "accounts.google.com.invalid", 1),
			200,
			"code\n",
		},
		{"failed onboarding", "failure", 500, "code\n"},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				_, prompt, loginErr := verificationLogin(
					t,
					t.Context(),
					dir,
					tc.input,
					nil,
					func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(tc.status)
						_, _ = io.WriteString(w, tc.body)
					},
				)
				if loginErr == nil || strings.Contains(prompt, ".invalid") ||
					strings.Contains(loginErr.Error(), "https://") {
					t.Fatal("expected a login failure without a verification URL in the error")
				}

				if tc.name == "closed input" && !errors.Is(loginErr, io.EOF) {
					t.Fatal(loginErr)
				}

				current, readErr := os.ReadFile(result.Path)
				if readErr != nil || !bytes.Equal(current, saved) {
					t.Fatal("failed verification changed the saved profile")
				}
			},
		)
	}
}
