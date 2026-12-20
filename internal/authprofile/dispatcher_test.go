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
		PortLogins: map[int]map[authprofile.ProviderKey]authprofile.ProfileID{
			11436: {
				"antigravity": "work",
				"anthropic":   "work",
				"codex":       "work",
			},
			11437: {
				"antigravity": "alt",
				"codex":       "work",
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
		PortLogins: map[int]map[authprofile.ProviderKey]authprofile.ProfileID{
			0: {"antigravity": "work"},
		},
	})
	if !errors.Is(err, authprofile.ErrInvalidPort) {
		t.Fatalf("invalid port error = %v, want ErrInvalidPort", err)
	}

	_, err = authprofile.NewDispatcher(authprofile.DispatcherOptions{
		PortLogins: map[int]map[authprofile.ProviderKey]authprofile.ProfileID{
			11436: {"antigravity": "../bad"},
		},
	})
	if !errors.Is(err, authprofile.ErrInvalidProfileID) {
		t.Fatalf("invalid profile error = %v, want ErrInvalidProfileID", err)
	}
}
