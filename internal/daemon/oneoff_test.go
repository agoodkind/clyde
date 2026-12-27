package daemon

import (
	"errors"
	"log/slog"
	"testing"

	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
)

func TestOneOffNamedAdapterRestrictsLoginsOnNewPort(t *testing.T) {
	cfg := config.NewConfigWithDefaults()
	cfg.Adapter.Listeners = map[string]config.AdapterListenerConfig{
		"work": {
			Port:    11436,
			Surface: config.AdapterIngressCursor,
			Logins:  map[string]string{"codex": "work"},
		},
	}
	opts := ListenerOptions{Mode: ListenerAdapter, Name: "work", Port: 50001}
	if err := opts.configure(cfg); err != nil {
		t.Fatal(err)
	}

	lookup := getAuthWithStateDir(cfg, slog.Default(), t.TempDir())
	ctx := authprofile.WithIngressPort(t.Context(), opts.Port)
	_, err := lookup(adapterresolver.ProviderAnthropic).Token(ctx)
	if !errors.Is(err, authprofile.ErrProviderNotExposed) {
		t.Fatalf("provider outside the login list: got %v, want ErrProviderNotExposed", err)
	}

	bindings, err := buildPortLogins(cfg.Adapter, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if profiles := bindings[opts.Port]["codex"]; len(profiles) != 1 || profiles[0] != "work" {
		t.Fatalf("unexpected Codex profiles: %v", profiles)
	}

	if cfg.Adapter.Listeners["work"].EffectiveSurface() != config.AdapterIngressCursor {
		t.Fatal("the named listener lost its Cursor contract")
	}
}

func TestOneOffMITMHooksRequireOptIn(t *testing.T) {
	original := config.NewConfigWithDefaults()
	original.MITM.Sentinel = "test-sentinel"
	original.MITM.AgentGateCommand = "test-gate"
	original.MITM.ReorientSummaryInjection = true

	for _, enabled := range []bool{false, true} {
		cfg := *original
		opts := ListenerOptions{Mode: ListenerMITM, Hooks: enabled}
		if err := opts.configure(&cfg); err != nil {
			t.Fatal(err)
		}

		want := 0
		if enabled {
			want = 3
		}

		if hooks := mitmRequestResponseHooks(&cfg); len(hooks) != want {
			t.Fatalf("hooks enabled=%t: got %d hooks, want %d", enabled, len(hooks), want)
		}
	}
}

func TestOneOffRejectsUnknownListener(t *testing.T) {
	for _, mode := range []ListenerMode{ListenerAdapter, ListenerMITM} {
		opts := ListenerOptions{Mode: mode, Name: "missing"}
		if err := opts.configure(config.NewConfigWithDefaults()); err == nil {
			t.Fatalf("%s accepted an unknown listener", mode)
		}
	}
}
