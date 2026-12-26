package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/providers/claude/oauthcredentials"
)

type fakeKeychain struct {
	mu        sync.Mutex
	byAccount map[string]*oauthcredentials.Tokens
}

func (k *fakeKeychain) set(account string, tokens *oauthcredentials.Tokens) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.byAccount[account] = tokens
}

func (k *fakeKeychain) run(
	_ context.Context,
	args []string,
) oauthcredentials.KeychainCommandResult {
	k.mu.Lock()
	defer k.mu.Unlock()

	account := ""

	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-a" {
			account = args[i+1]
		}
	}

	tokens, ok := k.byAccount[account]
	if !ok {
		return oauthcredentials.KeychainCommandResult{
			Stdout:   nil,
			Stderr:   []byte("item not found"),
			ExitCode: 44,
			Err:      errors.New("exit status 44"),
		}
	}

	encoded, err := json.Marshal(oauthcredentials.Document{ClaudeAIOauth: tokens})
	if err != nil {
		return oauthcredentials.KeychainCommandResult{
			Stdout:   nil,
			Stderr:   nil,
			ExitCode: 1,
			Err:      err,
		}
	}

	return oauthcredentials.KeychainCommandResult{
		Stdout:   encoded,
		Stderr:   nil,
		ExitCode: 0,
		Err:      nil,
	}
}

func newTestAuthManager(t *testing.T, keychain *fakeKeychain) *AuthManager {
	t.Helper()

	if runtime.GOOS != "darwin" {
		t.Skip("keychain reads run only on darwin")
	}

	manager := NewAuthManager(config.AdapterOAuth{}, t.TempDir())
	manager.platform = "darwin"
	manager.keychainRunner = keychain.run
	manager.currentUsername = func() string { return "test-user" }

	return manager
}

func liveTokens(access string, expiresIn time.Duration) *oauthcredentials.Tokens {
	return &oauthcredentials.Tokens{
		AccessToken:  access,
		RefreshToken: "refresh-" + access,
		ExpiresAt:    time.Now().Add(expiresIn).UnixMilli(),
	}
}

func TestAuthManagerSkipsLoggedOutDefaultKeychainItem(t *testing.T) {
	keychain := &fakeKeychain{
		byAccount: map[string]*oauthcredentials.Tokens{
			"test-user": liveTokens("access-live", time.Hour),
			"":          {AccessToken: "", RefreshToken: "", ExpiresAt: 0},
		},
	}
	manager := newTestAuthManager(t, keychain)

	token, err := manager.Token(t.Context())
	if err != nil {
		t.Fatalf("Token err = %v", err)
	}

	if token != "access-live" {
		t.Fatalf("token = %q, want access-live", token)
	}
}

func TestAuthManagerMovesToNextLoginAfterRejection(t *testing.T) {
	keychain := &fakeKeychain{
		byAccount: map[string]*oauthcredentials.Tokens{
			"test-user": liveTokens("access-first", 2*time.Hour),
			"":          liveTokens("access-second", time.Hour),
		},
	}
	manager := newTestAuthManager(t, keychain)

	first, err := manager.Token(t.Context())
	if err != nil || first != "access-first" {
		t.Fatalf("first Token = %q, %v; want access-first", first, err)
	}

	manager.RejectToken(t.Context(), first)
	second, err := manager.ForceRefresh(t.Context())
	if err != nil || second != "access-second" {
		t.Fatalf("ForceRefresh = %q, %v; want access-second", second, err)
	}

	manager.RejectToken(t.Context(), second)
	_, err = manager.ForceRefresh(t.Context())

	var credentialErr *AuthCredentialError
	if !errors.As(err, &credentialErr) {
		t.Fatalf("ForceRefresh err = %v, want AuthCredentialError", err)
	}

	fallback, err := manager.Token(t.Context())
	if err != nil || fallback == "" {
		t.Fatalf("Token after rejecting every login = %q, %v; want a login", fallback, err)
	}
}

func usageHeader(status string, fiveHourReset time.Time) http.Header {
	header := http.Header{}
	header.Set("Anthropic-Ratelimit-Unified-Status", status)
	header.Set("Anthropic-Ratelimit-Unified-5h-Reset", strconv.FormatInt(fiveHourReset.Unix(), 10))
	header.Set("Anthropic-Ratelimit-Unified-Reset", strconv.FormatInt(fiveHourReset.Unix(), 10))

	return header
}

func usageFor(status string, fiveHourReset time.Time) loginUsage {
	header := usageHeader(status, fiveHourReset)

	return loginUsageFromHeaders(header, unifiedStatus(header))
}

func TestAuthManagerPrefersSoonestUsageReset(t *testing.T) {
	keychain := &fakeKeychain{
		byAccount: map[string]*oauthcredentials.Tokens{
			"test-user": liveTokens("access-late", 2*time.Hour),
			"":          liveTokens("access-soon", time.Hour),
		},
	}
	manager := newTestAuthManager(t, keychain)
	now := time.Now()

	manager.recordLoginUsage("access-late", usageFor("allowed", now.Add(3*time.Hour)))
	manager.recordLoginUsage("access-soon", usageFor("allowed", now.Add(time.Hour)))

	token, err := manager.Token(t.Context())
	if err != nil || token != "access-soon" {
		t.Fatalf("Token = %q, %v; want access-soon", token, err)
	}

	manager.recordLoginUsage("access-soon", usageFor("rejected", now.Add(time.Hour)))

	token, err = manager.Token(t.Context())
	if err != nil || token != "access-late" {
		t.Fatalf("Token after usage limit = %q, %v; want access-late", token, err)
	}
}

func TestDoRetriesUsageLimitWithOtherLogin(t *testing.T) {
	keychain := &fakeKeychain{
		byAccount: map[string]*oauthcredentials.Tokens{
			"test-user": liveTokens("access-first", 2*time.Hour),
			"":          liveTokens("access-second", time.Hour),
		},
	}
	manager := newTestAuthManager(t, keychain)
	limitedUntil := time.Now().Add(time.Hour)

	var auths []string
	srv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auths = append(auths, r.Header.Get("Authorization"))
			if len(auths) == 1 {
				for name, values := range usageHeader("rejected", limitedUntil) {
					w.Header()[name] = values
				}

				w.WriteHeader(http.StatusTooManyRequests)

				return
			}

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}),
	)
	t.Cleanup(srv.Close)

	cli := &Client{
		http:         srv.Client(),
		oauth:        manager,
		flavorLoader: newWireFlavorsLoader(),
		cfg: Config{
			MessagesURL:           srv.URL + "/v1/messages",
			OAuthAnthropicVersion: "2023-06-01",
			BetaHeader:            "REDACTED-OAUTH-BETA",
			UserAgent:             "anthropic-test/0",
			CCVersion:             "1.0.0",
			CCEntrypoint:          "test",
			CaptureStore:          seedTestWireBaseline(t),
		},
	}

	resp, err := cli.do(
		t.Context(),
		Request{
			Model: "claude-test",
			Messages: []Message{
				{Role: "user", Content: []ContentBlock{{Type: "text", Text: "x"}}},
			},
			MaxTokens: 10,
		},
	)
	if err != nil {
		t.Fatalf("do: %v", err)
	}

	_ = resp.Body.Close()

	want := []string{"Bearer access-first", "Bearer access-second"}
	if !slices.Equal(auths, want) {
		t.Fatalf("auths = %v, want %v", auths, want)
	}
}

func TestAuthManagerClearsRejectionsAfterNewLogin(t *testing.T) {
	keychain := &fakeKeychain{
		byAccount: map[string]*oauthcredentials.Tokens{
			"test-user": liveTokens("access-old", time.Hour),
		},
	}
	manager := newTestAuthManager(t, keychain)

	old, err := manager.Token(t.Context())
	if err != nil {
		t.Fatalf("Token err = %v", err)
	}

	manager.RejectToken(t.Context(), old)
	keychain.set("test-user", liveTokens("access-new", time.Hour))

	fresh, err := manager.ForceRefresh(t.Context())
	if err != nil || fresh != "access-new" {
		t.Fatalf("ForceRefresh = %q, %v; want access-new", fresh, err)
	}

	if len(manager.states) != 0 {
		t.Fatalf("rejected = %d entries, want 0 after a new login", len(manager.states))
	}
}

func TestNewAuthManagerHonorsClaudeConfigDir(t *testing.T) {
	homeDir := t.TempDir()
	customDir := filepath.Join(t.TempDir(), "claude-custom")

	if err := os.MkdirAll(filepath.Join(homeDir, ".claude"), 0o700); err != nil {
		t.Fatalf("mkdir home .claude: %v", err)
	}

	if err := os.MkdirAll(customDir, 0o700); err != nil {
		t.Fatalf("mkdir custom dir: %v", err)
	}

	writeCreds := func(dir, accessToken string) {
		t.Helper()

		encoded, err := json.Marshal(oauthcredentials.Document{
			ClaudeAIOauth: liveTokens(accessToken, time.Hour),
		})
		if err != nil {
			t.Fatalf("marshal credentials: %v", err)
		}

		if err := os.WriteFile(
			filepath.Join(dir, ".credentials.json"),
			encoded,
			0o600,
		); err != nil {
			t.Fatalf("write .credentials.json: %v", err)
		}
	}

	writeCreds(filepath.Join(homeDir, ".claude"), "access-home")
	writeCreds(customDir, "access-custom")

	if err := os.WriteFile(
		filepath.Join(homeDir, ".claude.json"),
		[]byte(`{"oauthAccount":{"accountUuid":"acct-home"}}`),
		0o600,
	); err != nil {
		t.Fatalf("write home .claude.json: %v", err)
	}

	if err := os.WriteFile(
		filepath.Join(customDir, ".claude.json"),
		[]byte(`{"oauthAccount":{"accountUuid":"acct-custom"}}`),
		0o600,
	); err != nil {
		t.Fatalf("write custom .claude.json: %v", err)
	}

	t.Setenv("HOME", homeDir)
	t.Setenv("CLAUDE_CONFIG_DIR", customDir)

	manager := NewAuthManager(config.AdapterOAuth{}, "")
	manager.platform = "linux"

	token, err := manager.Token(t.Context())
	if err != nil {
		t.Fatalf("Token err = %v", err)
	}

	if token != "access-custom" {
		t.Fatalf("token = %q, want access-custom", token)
	}

	accountUUID, err := AccountUUIDFromClaudeConfig()
	if err != nil {
		t.Fatalf("AccountUUIDFromClaudeConfig err = %v", err)
	}

	if accountUUID != "acct-custom" {
		t.Fatalf("accountUUID = %q, want acct-custom", accountUUID)
	}

	wantService := oauthcredentials.KeychainServiceForConfigDir(
		oauthcredentials.DefaultKeychainService,
		homeDir,
		customDir,
	)
	gotService := manager.readOptions().KeychainService
	if gotService != wantService {
		t.Fatalf("readOptions().KeychainService = %q, want %q", gotService, wantService)
	}

	suffix, ok := strings.CutPrefix(gotService, oauthcredentials.DefaultKeychainService+"-")
	if !ok || len(suffix) != 8 {
		t.Fatalf("readOptions().KeychainService = %q, want -<8-hex> suffix", gotService)
	}

	overrideManager := NewAuthManager(
		config.AdapterOAuth{KeychainService: "explicit-service"},
		"",
	)
	if got := overrideManager.readOptions().KeychainService; got != "explicit-service" {
		t.Fatalf("override KeychainService = %q, want explicit-service", got)
	}
}

func TestAuthManagerRejectsMissingInferenceScope(t *testing.T) {
	writeTokens := func(t *testing.T, dir string, tokens *oauthcredentials.Tokens) {
		t.Helper()

		encoded, err := json.Marshal(oauthcredentials.Document{ClaudeAIOauth: tokens})
		if err != nil {
			t.Fatalf("marshal credentials: %v", err)
		}

		if err := os.WriteFile(
			filepath.Join(dir, ".credentials.json"),
			encoded,
			0o600,
		); err != nil {
			t.Fatalf("write .credentials.json: %v", err)
		}
	}

	t.Run(
		"missing user:inference returns AuthCredentialError",
		func(t *testing.T) {
			dir := t.TempDir()
			tokens := liveTokens("access-profile-only", time.Hour)
			tokens.Scopes = []string{"user:profile"}
			writeTokens(t, dir, tokens)

			manager := NewAuthManager(config.AdapterOAuth{}, dir)
			manager.platform = "linux"

			_, err := manager.Token(t.Context())
			var credentialErr *AuthCredentialError
			if !errors.As(err, &credentialErr) {
				t.Fatalf("Token err = %v, want *AuthCredentialError", err)
			}

			if !strings.Contains(credentialErr.Message, "oauth_scope_insufficient") {
				t.Fatalf(
					"credentialErr.Message = %q, want oauth_scope_insufficient",
					credentialErr.Message,
				)
			}

			if !strings.Contains(credentialErr.Error(), "inference_scope=false") {
				t.Fatalf(
					"credentialErr.Error() = %q, want inference_scope=false",
					credentialErr.Error(),
				)
			}
		},
	)

	t.Run(
		"with user:inference succeeds",
		func(t *testing.T) {
			dir := t.TempDir()
			tokens := liveTokens("access-with-scope", time.Hour)
			tokens.Scopes = []string{"user:profile", "user:inference"}
			writeTokens(t, dir, tokens)

			manager := NewAuthManager(config.AdapterOAuth{}, dir)
			manager.platform = "linux"

			got, err := manager.Token(t.Context())
			if err != nil {
				t.Fatalf("Token err = %v", err)
			}

			if got != "access-with-scope" {
				t.Fatalf("token = %q, want access-with-scope", got)
			}
		},
	)

	t.Run(
		"with empty scopes succeeds",
		func(t *testing.T) {
			dir := t.TempDir()
			tokens := liveTokens("access-no-scopes", time.Hour)
			tokens.Scopes = nil
			writeTokens(t, dir, tokens)

			manager := NewAuthManager(config.AdapterOAuth{}, dir)
			manager.platform = "linux"

			got, err := manager.Token(t.Context())
			if err != nil {
				t.Fatalf("Token err = %v", err)
			}

			if got != "access-no-scopes" {
				t.Fatalf("token = %q, want access-no-scopes", got)
			}
		},
	)
}
