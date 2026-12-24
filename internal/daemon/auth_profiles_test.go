package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	adapteranthropic "goodkind.io/clyde/internal/adapter/anthropic"
	adapterantigravity "goodkind.io/clyde/internal/adapter/antigravity"
	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
	antigravityoauthcredentials "goodkind.io/clyde/internal/providers/antigravity/oauthcredentials"
	claudeoauthcredentials "goodkind.io/clyde/internal/providers/claude/oauthcredentials"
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
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			11434: {"antigravity": {authprofile.DefaultProfile}},
			11436: {"antigravity": {"work"}},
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

func daemonTestJWT(t *testing.T, exp int64) string {
	t.Helper()
	claims, err := json.Marshal(map[string]int64{"exp": exp})
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}

	return "hdr." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
}

func TestAnthropicAndCodexProfileLoadersIsolateManagers(t *testing.T) {
	stateDir := t.TempDir()
	expiry := time.Now().Add(time.Hour)

	for _, entry := range []struct {
		profile authprofile.ProfileID
		token   string
	}{
		{profile: "work", token: "anth-work-token"},
		{profile: "personal", token: "anth-personal-token"},
	} {
		payload, err := json.Marshal(claudeoauthcredentials.Document{
			ClaudeAIOauth: &claudeoauthcredentials.Tokens{
				AccessToken:  entry.token,
				RefreshToken: "refresh-" + entry.token,
				ExpiresAt:    expiry.UnixMilli(),
			},
		})
		if err != nil {
			t.Fatalf("marshal anthropic %s: %v", entry.profile, err)
		}

		if _, _, err := claudeoauthcredentials.WriteProfile(
			stateDir,
			entry.profile,
			payload,
		); err != nil {
			t.Fatalf("write anthropic %s: %v", entry.profile, err)
		}
	}

	defaultCodexFile := filepath.Join(t.TempDir(), "codex-default.json")
	defaultCodexToken := daemonTestJWT(t, expiry.Unix())
	workCodexToken := daemonTestJWT(t, expiry.Add(time.Hour).Unix())
	personalCodexToken := daemonTestJWT(t, expiry.Add(2*time.Hour).Unix())

	if err := os.WriteFile(
		defaultCodexFile,
		[]byte(`{"tokens":{"access_token":"`+defaultCodexToken+`","account_id":"acct-default"}}`),
		0o600,
	); err != nil {
		t.Fatalf("write default codex file: %v", err)
	}

	for _, entry := range []struct {
		profile   authprofile.ProfileID
		token     string
		accountID string
	}{
		{profile: "work", token: workCodexToken, accountID: "acct-work"},
		{profile: "personal", token: personalCodexToken, accountID: "acct-personal"},
	} {
		payload := []byte(
			`{"tokens":{"access_token":"` + entry.token + `","account_id":"` + entry.accountID + `"}}`,
		)
		if _, _, err := adaptercodex.WriteProfile(stateDir, entry.profile, payload); err != nil {
			t.Fatalf("write codex %s: %v", entry.profile, err)
		}
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	anthLoader := newAnthropicProfileLoader(config.AdapterOAuth{}, stateDir)
	anthWork, err := anthLoader("work")
	if err != nil {
		t.Fatalf("load anthropic work: %v", err)
	}

	anthPersonal, err := anthLoader("personal")
	if err != nil {
		t.Fatalf("load anthropic personal: %v", err)
	}

	anthWorkMgr, ok := anthWork.(*adapteranthropic.AuthManager)
	if !ok {
		t.Fatalf("anthropic work type = %T, want *adapteranthropic.AuthManager", anthWork)
	}

	anthPersonalMgr, ok := anthPersonal.(*adapteranthropic.AuthManager)
	if !ok {
		t.Fatalf("anthropic personal type = %T, want *adapteranthropic.AuthManager", anthPersonal)
	}

	if anthWorkMgr == anthPersonalMgr {
		t.Fatal("anthropic loader returned one shared AuthManager for distinct profiles")
	}

	if _, err := anthLoader("../escape"); !errors.Is(err, authprofile.ErrInvalidProfileID) {
		t.Fatalf("anthropic invalid profile error = %v, want ErrInvalidProfileID", err)
	}

	codexLoader := newCodexProfileLoader(defaultCodexFile, stateDir, logger)
	codexDefault, err := codexLoader(authprofile.DefaultProfile)
	if err != nil {
		t.Fatalf("load codex default: %v", err)
	}

	codexWork, err := codexLoader("work")
	if err != nil {
		t.Fatalf("load codex work: %v", err)
	}

	codexDefaultMgr, ok := codexDefault.(*adaptercodex.AuthManager)
	if !ok {
		t.Fatalf("codex default type = %T, want *adaptercodex.AuthManager", codexDefault)
	}

	codexWorkMgr, ok := codexWork.(*adaptercodex.AuthManager)
	if !ok {
		t.Fatalf("codex work type = %T, want *adaptercodex.AuthManager", codexWork)
	}

	if codexDefaultMgr == codexWorkMgr {
		t.Fatal("codex loader returned one shared AuthManager for distinct profiles")
	}

	if _, err := codexLoader("../escape"); !errors.Is(err, authprofile.ErrInvalidProfileID) {
		t.Fatalf("codex invalid profile error = %v, want ErrInvalidProfileID", err)
	}

	cfg := config.NewConfig()
	cfg.Adapter.Codex.AuthFile = defaultCodexFile
	cfg.Adapter.Listeners = map[string]config.AdapterListenerConfig{
		"work": {
			Port:    11436,
			Surface: config.AdapterIngressOpenAI,
			Logins: map[string]string{
				"anthropic": "work",
				"codex":     "work",
			},
		},
		"personal": {
			Port:    11437,
			Surface: config.AdapterIngressOpenAI,
			Logins: map[string]string{
				"anthropic": "personal",
				"codex":     "personal",
			},
		},
	}

	lookup := getAuthWithStateDir(cfg, logger, stateDir)
	anthAuth := lookup(adapterresolver.ProviderAnthropic)
	codexAuth := lookup(adapterresolver.ProviderCodex)

	workCtx := authprofile.WithIngressPort(t.Context(), 11436)
	personalCtx := authprofile.WithIngressPort(t.Context(), 11437)
	defaultCtx := authprofile.WithIngressPort(t.Context(), 11434)

	if tok, err := anthAuth.Token(workCtx); err != nil || tok != "anth-work-token" {
		t.Fatalf("anthropic work port token = (%q, %v), want anth-work-token", tok, err)
	}

	if tok, err := anthAuth.Token(personalCtx); err != nil || tok != "anth-personal-token" {
		t.Fatalf("anthropic personal port token = (%q, %v), want anth-personal-token", tok, err)
	}

	if tok, err := codexAuth.Token(defaultCtx); err != nil || tok != defaultCodexToken {
		t.Fatalf("codex default port token = (%q, %v), want %q", tok, err, defaultCodexToken)
	}

	if tok, err := codexAuth.Token(workCtx); err != nil || tok != workCodexToken {
		t.Fatalf("codex work port token = (%q, %v), want %q", tok, err, workCodexToken)
	}

	if tok, err := codexAuth.Token(personalCtx); err != nil || tok != personalCodexToken {
		t.Fatalf("codex personal port token = (%q, %v), want %q", tok, err, personalCodexToken)
	}

	codexAcctLookup, ok := codexAuth.(interface {
		AccountID(context.Context) (string, error)
	})
	if !ok {
		t.Fatalf("codex auth handle %T does not expose AccountID", codexAuth)
	}

	if acct, err := codexAcctLookup.AccountID(defaultCtx); err != nil || acct != "acct-default" {
		t.Fatalf("codex default port account ID = (%q, %v), want acct-default", acct, err)
	}

	if acct, err := codexAcctLookup.AccountID(workCtx); err != nil || acct != "acct-work" {
		t.Fatalf("codex work port account ID = (%q, %v), want acct-work", acct, err)
	}

	if acct, err := codexAcctLookup.AccountID(personalCtx); err != nil || acct != "acct-personal" {
		t.Fatalf("codex personal port account ID = (%q, %v), want acct-personal", acct, err)
	}
}
