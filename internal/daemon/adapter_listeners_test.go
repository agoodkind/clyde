package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
)

func TestBuildPortLogins(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	got, err := buildPortLogins(
		config.AdapterConfig{
			LoginPools: map[string]config.AdapterLoginPoolConfig{
				"gemini_primary": {
					Provider: "antigravity",
					Profiles: []string{"turnsandcolds", "default"},
				},
			},
			Listeners: map[string]config.AdapterListenerConfig{
				"personal": {
					Port: 11436,
					Logins: map[string]string{
						"antigravity": "gemini_primary",
						"codex":       "default",
					},
				},
			},
		},
		stateDir,
	)
	if err != nil {
		t.Fatalf("buildPortLogins: %v", err)
	}

	if len(got[11436]["antigravity"]) != 2 ||
		got[11436]["antigravity"][0] != "turnsandcolds" ||
		got[11436]["antigravity"][1] != "default" ||
		len(got[11436]["codex"]) != 1 || got[11436]["codex"][0] != "default" {
		t.Fatalf("portLogins[11436] = %+v", got[11436])
	}

	if _, err := buildPortLogins(
		config.AdapterConfig{
			Listeners: map[string]config.AdapterListenerConfig{
				"bad": {
					Port:   11437,
					Logins: map[string]string{"codex": "INVALID"},
				},
			},
		},
		stateDir,
	); err == nil {
		t.Fatalf("expected invalid profile ID error, got nil")
	}

	store, err := authprofile.NewStore(stateDir, "antigravity")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	if _, err := store.Write("work", []byte(`{"token":{"access_token":"tok"}}`)); err != nil {
		t.Fatalf("store.Write: %v", err)
	}

	if _, err := buildPortLogins(
		config.AdapterConfig{
			LoginPools: map[string]config.AdapterLoginPoolConfig{
				"work": {
					Provider: "antigravity",
					Profiles: []string{"turnsandcolds", "default"},
				},
			},
			Listeners: map[string]config.AdapterListenerConfig{
				"shadow": {
					Port:   11438,
					Logins: map[string]string{"antigravity": "work"},
				},
			},
		},
		stateDir,
	); !errors.Is(err, errLoginPoolShadowsSavedProfile) {
		t.Fatalf("shadowing error = %v, want errLoginPoolShadowsSavedProfile", err)
	}
}

func TestGetAuthWiresPortLoginsIntoDispatcher(t *testing.T) {
	t.Parallel()

	cfg := config.NewConfig()
	cfg.Adapter.Antigravity.Enabled = true
	cfg.Adapter.Listeners = map[string]config.AdapterListenerConfig{
		"personal": {
			Port:    11436,
			Surface: config.AdapterIngressOpenAI,
			Logins: map[string]string{
				"codex": "work",
			},
		},
	}

	lookup := getAuth(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	anthropicAuth := lookup(adapterresolver.ProviderAnthropic)
	if anthropicAuth == nil {
		t.Fatalf("expected non-nil anthropic auth handle")
	}

	customCtx := authprofile.WithIngressPort(context.Background(), 11436)

	_, err := anthropicAuth.Token(customCtx)
	if !errors.Is(err, authprofile.ErrProviderNotExposed) {
		t.Fatalf("omitted provider token error = %v, want ErrProviderNotExposed", err)
	}
}

func TestInheritedListenerFilesIncludesCustomAdapterListenersSorted(t *testing.T) {
	daemonLis, _ := boundLoopbackListener(t)
	adapterLis, _ := boundLoopbackListener(t)
	zetaLis, zetaCfg := boundLoopbackListener(t)
	alphaLis, alphaCfg := boundLoopbackListener(t)

	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)

	clydeConfigDir := filepath.Join(configHome, "clyde")
	if err := os.MkdirAll(clydeConfigDir, 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}

	tomlBody := fmt.Sprintf(
		`[adapter]
enabled = true
host = "::1"

[adapter.listeners.alpha]
port = %d
logins = { codex = "default" }

[adapter.listeners.zeta]
port = %d
logins = { antigravity = "personal" }
`,
		alphaCfg.Port,
		zetaCfg.Port,
	)
	if err := os.WriteFile(
		filepath.Join(clydeConfigDir, "config.toml"),
		[]byte(tomlBody),
		0o600,
	); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	runtime := &runtimeServices{
		listener:        daemonLis,
		adapterListener: adapterLis,
		adapterExtraListeners: map[string]net.Listener{
			"zeta":  zetaLis,
			"alpha": alphaLis,
		},
	}

	files, specs, cleanup, err := inheritedListenerFiles(runtime)
	if err != nil {
		t.Fatalf("inheritedListenerFiles: %v", err)
	}

	defer cleanup()

	if len(files) != 4 || len(specs) != 4 {
		t.Fatalf("got %d files and %d specs, want 4", len(files), len(specs))
	}

	wantNames := []string{
		listenerNameDaemon,
		listenerNameAdapter,
		adapterCustomListenerKey("alpha"),
		adapterCustomListenerKey("zeta"),
	}
	for i, want := range wantNames {
		if specs[i].Name != want {
			t.Fatalf("specs[%d].Name = %q, want %q", i, specs[i].Name, want)
		}
	}
}

func TestValidateAdapterExtraListenerSet(t *testing.T) {
	t.Parallel()

	alphaLis, alphaCfg := boundLoopbackListener(t)
	runtime := &runtimeServices{
		adapterExtraListeners: map[string]net.Listener{
			"alpha": alphaLis,
		},
	}

	matching := &config.Config{}
	matching.Adapter.Host = "::1"

	matching.Adapter.Listeners = map[string]config.AdapterListenerConfig{
		"alpha": {Port: alphaCfg.Port, Surface: config.AdapterIngressOpenAI},
	}
	if err := validateAdapterExtraListenerSet(runtime, matching); err != nil {
		t.Fatalf("matching custom listener set must reload hot, got: %v", err)
	}

	added := &config.Config{}
	added.Adapter.Host = "::1"

	added.Adapter.Listeners = map[string]config.AdapterListenerConfig{
		"alpha": {Port: alphaCfg.Port},
		"beta":  {Port: alphaCfg.Port + 1},
	}
	if err := validateAdapterExtraListenerSet(runtime, added); err == nil ||
		!strings.Contains(err.Error(), "listener set changed") {
		t.Fatalf("added listener error = %v, want listener set changed", err)
	}

	removed := &config.Config{}
	removed.Adapter.Host = "::1"

	removed.Adapter.Listeners = map[string]config.AdapterListenerConfig{}
	if err := validateAdapterExtraListenerSet(runtime, removed); err == nil ||
		!strings.Contains(err.Error(), "listener set changed") {
		t.Fatalf("removed listener error = %v, want listener set changed", err)
	}

	renamed := &config.Config{}
	renamed.Adapter.Host = "::1"

	renamed.Adapter.Listeners = map[string]config.AdapterListenerConfig{
		"beta": {Port: alphaCfg.Port},
	}
	if err := validateAdapterExtraListenerSet(runtime, renamed); err == nil ||
		!strings.Contains(err.Error(), "removed") {
		t.Fatalf("renamed listener error = %v, want removed", err)
	}

	moved := &config.Config{}
	moved.Adapter.Host = "::1"

	moved.Adapter.Listeners = map[string]config.AdapterListenerConfig{
		"alpha": {Port: alphaCfg.Port + 1},
	}
	if err := validateAdapterExtraListenerSet(runtime, moved); err == nil ||
		!strings.Contains(err.Error(), "address changed") {
		t.Fatalf("moved listener error = %v, want address changed", err)
	}
}

func TestHasInheritedAdapterListenerDetectsCustomPrefix(t *testing.T) {
	t.Parallel()

	lis, _ := boundLoopbackListener(t)
	if !hasInheritedAdapterListener(inheritedRuntime{
		listeners: map[string]net.Listener{
			adapterCustomListenerKey("alpha"): lis,
		},
	}) {
		t.Fatalf("expected custom adapter listener prefix to be detected")
	}

	if hasInheritedAdapterListener(inheritedRuntime{
		listeners: map[string]net.Listener{
			listenerNameDaemon: lis,
		},
	}) {
		t.Fatalf("daemon listener must not match adapter listener check")
	}
}

func TestStatusSnapshotIncludesCustomAdapterListeners(t *testing.T) {
	t.Parallel()

	daemonLis, _ := boundLoopbackListener(t)
	extraLis, _ := boundLoopbackListener(t)
	runtime := &runtimeServices{
		listener: daemonLis,
		adapterExtraListeners: map[string]net.Listener{
			"personal": extraLis,
		},
	}
	runtime.currentConfig.Store(config.NewConfig())

	snapshot := runtime.statusSnapshot()
	found := false

	wantName := adapterCustomListenerKey("personal")

	for _, entry := range snapshot.Listeners {
		if entry.Name == wantName && entry.Address == extraLis.Addr().String() {
			found = true

			break
		}
	}

	if !found {
		t.Fatalf(
			"statusSnapshot listeners %v missing %s at %s",
			snapshot.Listeners,
			wantName,
			extraLis.Addr().String(),
		)
	}
}
