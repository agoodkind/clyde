package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	adapterantigravity "goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
	antigravityoauthcredentials "goodkind.io/clyde/internal/providers/antigravity/oauthcredentials"
)

func TestAntigravityProfileLoaderIsolatesAuthManagers(t *testing.T) {
	stateDir := t.TempDir()
	expiry := time.Now().Add(time.Hour).UTC()

	if _, err := antigravityoauthcredentials.WriteManagedProfileDocument(
		stateDir,
		authprofile.DefaultProfile,
		antigravityoauthcredentials.Document{
			Token: &antigravityoauthcredentials.Token{
				AccessToken:  "default-profile-token",
				TokenType:    "Bearer",
				RefreshToken: "default-profile-refresh",
				Expiry:       expiry,
			},
			AuthMethod:     "oauth",
			ClientIDSHA256: antigravityoauthcredentials.ClientIDDigest("fixture-client-id"),
		},
	); err != nil {
		t.Fatalf("write default profile: %v", err)
	}

	if _, err := antigravityoauthcredentials.WriteManagedProfileDocument(
		stateDir,
		"work",
		antigravityoauthcredentials.Document{
			Token: &antigravityoauthcredentials.Token{
				AccessToken:  "work-profile-token",
				TokenType:    "Bearer",
				RefreshToken: "work-profile-refresh",
				Expiry:       expiry,
			},
			AuthMethod:     "oauth",
			ClientIDSHA256: antigravityoauthcredentials.ClientIDDigest("fixture-client-id"),
		},
	); err != nil {
		t.Fatalf("write work profile: %v", err)
	}

	settings := config.AdapterAntigravity{
		Enabled:      true,
		ClientID:     "fixture-client-id",
		ClientSecret: "fixture-client-secret",
	}

	loader := newAntigravityProfileLoader(settings, stateDir)

	defaultSource, err := loader(authprofile.DefaultProfile)
	if err != nil {
		t.Fatalf("load default profile: %v", err)
	}

	workSource, err := loader("work")
	if err != nil {
		t.Fatalf("load work profile: %v", err)
	}

	defaultManager, ok := defaultSource.(*adapterantigravity.AuthManager)
	if !ok {
		t.Fatalf("default source type = %T, want *adapterantigravity.AuthManager", defaultSource)
	}

	workManager, ok := workSource.(*adapterantigravity.AuthManager)
	if !ok {
		t.Fatalf("work source type = %T, want *adapterantigravity.AuthManager", workSource)
	}

	if defaultManager == workManager {
		t.Fatal("profile loader returned one shared AuthManager for distinct profiles")
	}

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
			"antigravity": loader,
		},
		PortLogins: map[int]map[authprofile.ProviderKey]authprofile.ProfileID{
			11434: {"antigravity": authprofile.DefaultProfile},
			11436: {"antigravity": "work"},
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	scoped := dispatcher.ProviderAuth("antigravity")
	defaultToken, err := scoped.Token(authprofile.WithIngressPort(t.Context(), 11434))
	if err != nil || defaultToken != "default-profile-token" {
		t.Fatalf("default port token = (%q, %v), want default-profile-token", defaultToken, err)
	}

	workToken, err := scoped.Token(authprofile.WithIngressPort(t.Context(), 11436))
	if err != nil || workToken != "work-profile-token" {
		t.Fatalf("work port token = (%q, %v), want work-profile-token", workToken, err)
	}
}

func TestAntigravityProfileLoaderRejectsInvalidProfileAndRetainsSetupError(t *testing.T) {
	loader := newAntigravityProfileLoader(config.AdapterAntigravity{Enabled: true}, t.TempDir())

	if _, err := loader("../escape"); !errors.Is(err, authprofile.ErrInvalidProfileID) {
		t.Fatalf("invalid profile error = %v, want ErrInvalidProfileID", err)
	}

	source, err := loader(authprofile.DefaultProfile)
	if err != nil {
		t.Fatalf("missing client config should return unavailable source: %v", err)
	}

	if _, tokenErr := source.Token(context.Background()); tokenErr == nil {
		t.Fatal("expected unavailable auth source to return setup error")
	}
}
