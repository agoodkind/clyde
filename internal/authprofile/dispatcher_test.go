package authprofile_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"goodkind.io/clyde/internal/authprofile"
)

type countingRefreshSource struct {
	token   string
	refresh string
	calls   atomic.Int32
}

func (source *countingRefreshSource) Token(context.Context) (string, error) {
	return source.token, nil
}

func (source *countingRefreshSource) ForceRefresh(context.Context) (string, error) {
	source.calls.Add(1)

	return source.refresh, nil
}

func TestDispatcherResolvesDefaultCustomAndOmittedPorts(t *testing.T) {
	t.Parallel()

	var codexWorkLoads atomic.Int32
	refreshSource := &countingRefreshSource{
		token:   "codex-work-access",
		refresh: "codex-work-refreshed",
	}

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
			"antigravity": func(profile authprofile.ProfileID) (authprofile.TokenSource, error) {
				return authprofile.TokenSourceFunc(func(context.Context) (string, error) {
					return "ag-" + profile.String(), nil
				}), nil
			},
			"anthropic": func(profile authprofile.ProfileID) (authprofile.TokenSource, error) {
				return authprofile.TokenSourceFunc(func(context.Context) (string, error) {
					return "anth-" + profile.String(), nil
				}), nil
			},
			"codex": func(profile authprofile.ProfileID) (authprofile.TokenSource, error) {
				if profile == "work" {
					codexWorkLoads.Add(1)

					return refreshSource, nil
				}

				return authprofile.TokenSourceFunc(func(context.Context) (string, error) {
					return "codex-" + profile.String(), nil
				}), nil
			},
		},
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			11436: {
				"antigravity": {"work"},
				"anthropic":   {"work"},
				"codex":       {"work"},
			},
			11437: {
				"antigravity": {"alt"},
				"codex":       {"work"},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	defaultCtx := authprofile.WithIngressPort(context.Background(), 11434)
	port11436Ctx := authprofile.WithIngressPort(context.Background(), 11436)
	port11437Ctx := authprofile.WithIngressPort(context.Background(), 11437)

	if !dispatcher.AllowsProvider(defaultCtx, "anthropic") {
		t.Fatal("default port 11434 should allow anthropic")
	}

	if !dispatcher.AllowsProvider(port11437Ctx, "antigravity") ||
		!dispatcher.AllowsProvider(port11437Ctx, "codex") {
		t.Fatal("port 11437 should allow antigravity and codex")
	}

	if dispatcher.AllowsProvider(port11437Ctx, "anthropic") {
		t.Fatal("port 11437 should reject omitted provider anthropic")
	}

	antigravityAuth := dispatcher.ProviderAuth("antigravity")
	anthropicAuth := dispatcher.ProviderAuth("anthropic")
	codexAuth := dispatcher.ProviderAuth("codex")
	if dispatcher.ProviderAuth("unregistered") != nil {
		t.Fatal("unregistered provider should return nil auth")
	}

	gotDefault, err := antigravityAuth.Token(defaultCtx)
	if err != nil || gotDefault != "ag-default" {
		t.Fatalf("default antigravity token = (%q, %v), want ag-default", gotDefault, err)
	}

	gotAlt, err := antigravityAuth.Token(port11437Ctx)
	if err != nil || gotAlt != "ag-alt" {
		t.Fatalf("port 11437 antigravity token = (%q, %v), want ag-alt", gotAlt, err)
	}

	if _, err := anthropicAuth.Token(port11437Ctx); !errors.Is(
		err,
		authprofile.ErrProviderNotExposed,
	) {
		t.Fatalf("omitted anthropic on 11437 error = %v, want ErrProviderNotExposed", err)
	}

	got11436Codex, err := codexAuth.Token(port11436Ctx)
	if err != nil || got11436Codex != "codex-work-access" {
		t.Fatalf("port 11436 codex token = (%q, %v)", got11436Codex, err)
	}

	got11437Codex, err := codexAuth.Token(port11437Ctx)
	if err != nil || got11437Codex != "codex-work-access" {
		t.Fatalf("port 11437 codex token = (%q, %v)", got11437Codex, err)
	}

	if loads := codexWorkLoads.Load(); loads != 1 {
		t.Fatalf("codex work loader called %d times across ports 11436 and 11437, want 1", loads)
	}

	refreshed, err := codexAuth.ForceRefresh(port11437Ctx)
	if err != nil || refreshed != "codex-work-refreshed" || refreshSource.calls.Load() != 1 {
		t.Fatalf("ForceRefresh = (%q, %v, calls=%d)", refreshed, err, refreshSource.calls.Load())
	}

	fallbackRefresh, err := antigravityAuth.ForceRefresh(port11437Ctx)
	if err != nil || fallbackRefresh != "ag-alt" {
		t.Fatalf("ForceRefresh fallback = (%q, %v), want ag-alt", fallbackRefresh, err)
	}
}

func TestNewDispatcherRejectsInvalidOptions(t *testing.T) {
	t.Parallel()

	_, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			0: {"antigravity": {"work"}},
		},
	})
	if !errors.Is(err, authprofile.ErrInvalidPort) {
		t.Fatalf("invalid port error = %v, want ErrInvalidPort", err)
	}

	_, err = authprofile.NewDispatcher(authprofile.DispatcherOptions{
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			11436: {"antigravity": {"../bad"}},
		},
	})
	if !errors.Is(err, authprofile.ErrInvalidProfileID) {
		t.Fatalf("invalid profile error = %v, want ErrInvalidProfileID", err)
	}

	_, err = authprofile.NewDispatcher(authprofile.DispatcherOptions{
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			11436: {"antigravity": nil},
		},
	})
	if !errors.Is(err, authprofile.ErrEmptyProfileList) {
		t.Fatalf("empty profile list error = %v, want ErrEmptyProfileList", err)
	}

	_, err = authprofile.NewDispatcher(authprofile.DispatcherOptions{
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			11436: {"antigravity": {"work", "work"}},
		},
	})
	if !errors.Is(err, authprofile.ErrDuplicateProfile) {
		t.Fatalf("duplicate profile error = %v, want ErrDuplicateProfile", err)
	}
}

func TestDispatcherResolveProfilesAndProfileOverride(t *testing.T) {
	t.Parallel()

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
			"antigravity": func(profile authprofile.ProfileID) (authprofile.TokenSource, error) {
				return authprofile.TokenSourceFunc(func(context.Context) (string, error) {
					return "ag-" + profile.String(), nil
				}), nil
			},
		},
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			11438: {"antigravity": {"turnsandcolds", "default"}},
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	portCtx := authprofile.WithIngressPort(context.Background(), 11438)
	profiles, err := dispatcher.ResolveProfiles(portCtx, "antigravity")
	if err != nil {
		t.Fatalf("ResolveProfiles: %v", err)
	}

	if len(profiles) != 2 || profiles[0] != "turnsandcolds" || profiles[1] != "default" {
		t.Fatalf("ResolveProfiles = %v, want [turnsandcolds default]", profiles)
	}

	scoped := dispatcher.ProviderAuth("antigravity")
	firstToken, err := scoped.Token(portCtx)
	if err != nil || firstToken != "ag-turnsandcolds" {
		t.Fatalf("Token(default order) = (%q, %v), want ag-turnsandcolds", firstToken, err)
	}

	overrideCtx := authprofile.WithProfileOverride(portCtx, "antigravity", "default")
	overrideToken, err := scoped.Token(overrideCtx)
	if err != nil || overrideToken != "ag-default" {
		t.Fatalf("Token(override) = (%q, %v), want ag-default", overrideToken, err)
	}

	otherProviderCtx := authprofile.WithProfileOverride(portCtx, "codex", "default")
	otherProviderToken, err := scoped.Token(otherProviderCtx)
	if err != nil || otherProviderToken != "ag-turnsandcolds" {
		t.Fatalf(
			"Token(other provider override) = (%q, %v), want ag-turnsandcolds",
			otherProviderToken,
			err,
		)
	}

	nonMemberCtx := authprofile.WithProfileOverride(portCtx, "antigravity", "unlisted")
	nonMemberToken, err := scoped.Token(nonMemberCtx)
	if err != nil || nonMemberToken != "ag-turnsandcolds" {
		t.Fatalf(
			"Token(non-member override) = (%q, %v), want ag-turnsandcolds",
			nonMemberToken,
			err,
		)
	}

	if !authprofile.HasFallbackProfileFromContext(
		authprofile.WithHasFallbackProfile(portCtx, true),
	) {
		t.Fatal("HasFallbackProfileFromContext should report true when set")
	}

	if authprofile.HasFallbackProfileFromContext(portCtx) {
		t.Fatal("HasFallbackProfileFromContext should default to false")
	}
}

type accountIDTestSource struct {
	token     string
	accountID string
}

func (source accountIDTestSource) Token(context.Context) (string, error) {
	return source.token, nil
}

func (source accountIDTestSource) AccountID(context.Context) (string, error) {
	return source.accountID, nil
}

func TestDispatcherForwardsAccountIDPerPort(t *testing.T) {
	t.Parallel()

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
			"codex": func(profile authprofile.ProfileID) (authprofile.TokenSource, error) {
				if profile == "plain" {
					return authprofile.TokenSourceFunc(func(context.Context) (string, error) {
						return "plain-token", nil
					}), nil
				}

				return accountIDTestSource{
					token:     "tok-" + profile.String(),
					accountID: "acct-" + profile.String(),
				}, nil
			},
		},
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			11436: {"codex": {"work"}},
			11437: {"codex": {"plain"}},
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	codexAuth := dispatcher.ProviderAuth("codex")
	defaultAcct, err := codexAuth.AccountID(
		authprofile.WithIngressPort(context.Background(), 11434),
	)
	if err != nil || defaultAcct != "acct-default" {
		t.Fatalf("default AccountID = (%q, %v), want acct-default", defaultAcct, err)
	}

	workAcct, err := codexAuth.AccountID(authprofile.WithIngressPort(context.Background(), 11436))
	if err != nil || workAcct != "acct-work" {
		t.Fatalf("work AccountID = (%q, %v), want acct-work", workAcct, err)
	}

	_, err = codexAuth.AccountID(authprofile.WithIngressPort(context.Background(), 11437))
	if !errors.Is(err, authprofile.ErrAccountIDUnavailable) {
		t.Fatalf("plain AccountID error = %v, want ErrAccountIDUnavailable", err)
	}
}
