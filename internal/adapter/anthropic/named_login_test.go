package anthropic

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/providers/claude/oauthcredentials"
)

func TestNewProfileAuthManagerIsolatesNamedProfileFromKeychain(t *testing.T) {
	stateDir := t.TempDir()
	keychain := &fakeKeychain{
		byAccount: map[string]*oauthcredentials.Tokens{
			"test-user": liveTokens("default-keychain-token", time.Hour),
			"":          liveTokens("fallback-keychain-token", time.Hour),
		},
	}

	// Missing named profile must fail rather than falling back to Keychain.
	missingMgr, err := NewProfileAuthManager(config.AdapterOAuth{}, stateDir, "work")
	if err != nil {
		t.Fatalf("NewProfileAuthManager(work): %v", err)
	}

	missingMgr.platform = "darwin"
	missingMgr.keychainRunner = keychain.run
	missingMgr.currentUsername = func() string { return "test-user" }

	if _, tokenErr := missingMgr.Token(t.Context()); tokenErr == nil {
		t.Fatal("expected missing named profile to fail instead of falling back to Keychain")
	}

	payload, err := json.Marshal(oauthcredentials.Document{
		ClaudeAIOauth: liveTokens("work-profile-token", time.Hour),
	})
	if err != nil {
		t.Fatalf("marshal work profile: %v", err)
	}

	writtenPath, _, err := oauthcredentials.WriteProfile(stateDir, "work", payload)
	if err != nil {
		t.Fatalf("WriteProfile(work): %v", err)
	}

	info, err := os.Stat(writtenPath)
	if err != nil {
		t.Fatalf("stat profile file: %v", err)
	}

	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("profile file mode = %o, want 0600", perm)
	}

	wantPath := filepath.Join(stateDir, "auth", "anthropic", "profiles", "work.json")
	if writtenPath != wantPath {
		t.Fatalf("profile path = %q, want %q", writtenPath, wantPath)
	}

	workMgr, err := NewProfileAuthManager(config.AdapterOAuth{}, stateDir, "work")
	if err != nil {
		t.Fatalf("NewProfileAuthManager(work): %v", err)
	}

	workMgr.platform = "darwin"
	workMgr.keychainRunner = keychain.run
	workMgr.currentUsername = func() string { return "test-user" }

	got, err := workMgr.Token(t.Context())
	if err != nil || got != "work-profile-token" {
		t.Fatalf("work Token = (%q, %v), want work-profile-token", got, err)
	}

	status, found, err := workMgr.Inspect(t.Context())
	if err != nil || !found || status.Source != "clyde:work" || !status.HasRefreshToken {
		t.Fatalf("work Inspect = (%+v, %v, %v)", status, found, err)
	}

	// Default profile stays bound to normal Keychain discovery.
	t.Run(
		"default_profile_uses_keychain",
		func(t *testing.T) {
			if runtime.GOOS != "darwin" {
				t.Skip("keychain reads run only on darwin")
			}

			defaultMgr, err := NewProfileAuthManager(
				config.AdapterOAuth{},
				stateDir,
				authprofile.DefaultProfile,
			)
			if err != nil {
				t.Fatalf("NewProfileAuthManager(default): %v", err)
			}

			defaultMgr.platform = "darwin"
			defaultMgr.keychainRunner = keychain.run
			defaultMgr.currentUsername = func() string { return "test-user" }

			defaultToken, err := defaultMgr.Token(t.Context())
			if err != nil || defaultToken != "default-keychain-token" {
				t.Fatalf("default Token = (%q, %v), want default-keychain-token", defaultToken, err)
			}
		},
	)
}

func TestNewProfileAuthManagerRejectsInvalidProfile(t *testing.T) {
	if _, err := NewProfileAuthManager(
		config.AdapterOAuth{},
		t.TempDir(),
		"../escape",
	); !errors.Is(err, authprofile.ErrInvalidProfileID) {
		t.Fatalf("error = %v, want ErrInvalidProfileID", err)
	}
}
