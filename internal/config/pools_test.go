package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/authprofile"
)

func TestLoadAdapterLoginPoolsAndResolveListenerProfiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	raw := `
[adapter]
port = 11434

[adapter.login_pools.gemini_primary]
provider = "antigravity"
profiles = ["turnsandcolds", "default"]

[adapter.listeners.gemini]
port = 11438
surface = "openai"
logins = { antigravity = "gemini_primary" }

[adapter.listeners.direct]
port = 11439
surface = "openai"
logins = { antigravity = "turnsandcolds" }
`
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(raw), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	cfg, err := loadConfig(dir)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	poolProfiles, err := ResolveListenerProfiles(
		cfg.Adapter,
		cfg.Adapter.Listeners["gemini"],
		"antigravity",
	)
	if err != nil {
		t.Fatalf("ResolveListenerProfiles(pool) error = %v", err)
	}

	wantPool := []authprofile.ProfileID{"turnsandcolds", "default"}
	if !slices.Equal(poolProfiles, wantPool) {
		t.Fatalf("ResolveListenerProfiles(pool) = %v, want %v", poolProfiles, wantPool)
	}

	directProfiles, err := ResolveListenerProfiles(
		cfg.Adapter,
		cfg.Adapter.Listeners["direct"],
		"antigravity",
	)
	if err != nil {
		t.Fatalf("ResolveListenerProfiles(direct) error = %v", err)
	}

	wantDirect := []authprofile.ProfileID{"turnsandcolds"}
	if !slices.Equal(directProfiles, wantDirect) {
		t.Fatalf("ResolveListenerProfiles(direct) = %v, want %v", directProfiles, wantDirect)
	}
}

func TestValidateAdapterLoginPoolsErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		adapter AdapterConfig
		wantErr string
	}{
		{
			name: "reserved default pool name",
			adapter: AdapterConfig{
				LoginPools: map[string]AdapterLoginPoolConfig{
					"default": {
						Provider: "antigravity",
						Profiles: []string{"turnsandcolds"},
					},
				},
			},
			wantErr: "cannot be \"default\"",
		},
		{
			name: "invalid pool slug",
			adapter: AdapterConfig{
				LoginPools: map[string]AdapterLoginPoolConfig{
					"Bad Pool": {
						Provider: "antigravity",
						Profiles: []string{"turnsandcolds"},
					},
				},
			},
			wantErr: "profile ID must be",
		},
		{
			name: "unsupported provider",
			adapter: AdapterConfig{
				LoginPools: map[string]AdapterLoginPoolConfig{
					"gemini_primary": {
						Provider: "passthrough_override",
						Profiles: []string{"turnsandcolds"},
					},
				},
			},
			wantErr: "unsupported provider",
		},
		{
			name: "empty profiles",
			adapter: AdapterConfig{
				LoginPools: map[string]AdapterLoginPoolConfig{
					"gemini_primary": {
						Provider: "antigravity",
						Profiles: nil,
					},
				},
			},
			wantErr: "profiles must be non-empty",
		},
		{
			name: "duplicate profile in pool",
			adapter: AdapterConfig{
				LoginPools: map[string]AdapterLoginPoolConfig{
					"gemini_primary": {
						Provider: "antigravity",
						Profiles: []string{"turnsandcolds", "turnsandcolds"},
					},
				},
			},
			wantErr: "duplicate profile",
		},
		{
			name: "pool references another pool name",
			adapter: AdapterConfig{
				LoginPools: map[string]AdapterLoginPoolConfig{
					"pool_a": {
						Provider: "antigravity",
						Profiles: []string{"turnsandcolds"},
					},
					"pool_b": {
						Provider: "antigravity",
						Profiles: []string{"pool_a", "default"},
					},
				},
			},
			wantErr: "cannot reference another pool",
		},
		{
			name: "listener references pool for different provider",
			adapter: AdapterConfig{
				Port: 11434,
				LoginPools: map[string]AdapterLoginPoolConfig{
					"gemini_primary": {
						Provider: "antigravity",
						Profiles: []string{"turnsandcolds", "default"},
					},
				},
				Listeners: map[string]AdapterListenerConfig{
					"claude": {
						Port:   11438,
						Logins: map[string]string{"anthropic": "gemini_primary"},
					},
				},
			},
			wantErr: "different provider",
		},
	}

	for _, test := range cases {
		t.Run(
			test.name,
			func(t *testing.T) {
				t.Parallel()
				cfg := test.adapter
				err := applyAdapterListenerDefaultsAndValidate(&cfg)
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", test.wantErr)
				}

				if !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("error = %q, want substring %q", err.Error(), test.wantErr)
				}
			},
		)
	}
}
