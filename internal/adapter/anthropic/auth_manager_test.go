package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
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

	if len(manager.rejected) != 0 {
		t.Fatalf("rejected = %d entries, want 0 after a new login", len(manager.rejected))
	}
}
