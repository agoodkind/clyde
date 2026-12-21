package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAdapterListenersValidDefaultsSurface(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	tomlBody := `
[adapter]
enabled = true
port = 11434
cursor_ingress_port = 11435

[adapter.listeners.personal_openai]
port = 11436
logins = { antigravity = "personal", codex = "default" }

[adapter.listeners.work_cursor]
port = 11437
surface = "cursor"
logins = { anthropic = "work-1", antigravity = "work_2" }
`
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(tomlBody), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	cfg, err := loadConfig(dir)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	personal := cfg.Adapter.Listeners["personal_openai"]
	if personal.Port != 11436 || personal.Surface != AdapterIngressOpenAI {
		t.Fatalf("personal listener = %+v, want port 11436 and surface openai", personal)
	}

	work := cfg.Adapter.Listeners["work_cursor"]
	if work.Port != 11437 || work.Surface != AdapterIngressCursor {
		t.Fatalf("work listener = %+v, want port 11437 and surface cursor", work)
	}
}

func TestApplyAdapterListenerDefaultsAndValidateRejectsInvalidConfigs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		adapter AdapterConfig
		wantErr string
	}{
		{
			name: "empty listener name",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					"": {Port: 11436, Logins: map[string]string{"codex": "default"}},
				},
			},
			wantErr: "invalid listener name",
		},
		{
			name: "whitespace listener name",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					"  ": {Port: 11436, Logins: map[string]string{"codex": "default"}},
				},
			},
			wantErr: "invalid listener name",
		},
		{
			name: "surrounding whitespace listener name",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					" alt ": {Port: 11436, Logins: map[string]string{"codex": "default"}},
				},
			},
			wantErr: "invalid listener name",
		},
		{
			name: "zero port",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					"alt": {Port: 0, Logins: map[string]string{"codex": "default"}},
				},
			},
			wantErr: "between 1 and 65535",
		},
		{
			name: "out of range port",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					"alt": {Port: 70000, Logins: map[string]string{"codex": "default"}},
				},
			},
			wantErr: "between 1 and 65535",
		},
		{
			name: "duplicate default adapter port",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					"alt": {Port: 11434, Logins: map[string]string{"codex": "default"}},
				},
			},
			wantErr: "duplicates adapter.port",
		},
		{
			name: "duplicate explicit adapter port",
			adapter: AdapterConfig{
				Port: 12000,
				Listeners: map[string]AdapterListenerConfig{
					"alt": {Port: 12000, Logins: map[string]string{"codex": "default"}},
				},
			},
			wantErr: "duplicates adapter.port",
		},
		{
			name: "duplicate cursor ingress port",
			adapter: AdapterConfig{
				CursorIngressPort: 11435,
				Listeners: map[string]AdapterListenerConfig{
					"alt": {Port: 11435, Logins: map[string]string{"codex": "default"}},
				},
			},
			wantErr: "duplicates adapter.cursor_ingress_port",
		},
		{
			name: "duplicate custom listener port",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					"alpha": {Port: 11436, Logins: map[string]string{"codex": "default"}},
					"beta":  {Port: 11436, Logins: map[string]string{"anthropic": "work"}},
				},
			},
			wantErr: "duplicates adapter.listeners.alpha",
		},
		{
			name: "unsupported surface",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					"alt": {
						Port:    11436,
						Surface: AdapterIngressAnthropic,
						Logins:  map[string]string{"anthropic": "default"},
					},
				},
			},
			wantErr: "must be \"openai\" or \"cursor\"",
		},
		{
			name: "whitespace surface",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					"alt": {
						Port:    11436,
						Surface: "   ",
						Logins:  map[string]string{"anthropic": "default"},
					},
				},
			},
			wantErr: "must be \"openai\" or \"cursor\"",
		},
		{
			name: "empty logins",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					"alt": {Port: 11436, Logins: map[string]string{}},
				},
			},
			wantErr: "logins must be non-empty",
		},
		{
			name: "unknown provider",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					"alt": {
						Port:   11436,
						Logins: map[string]string{"passthrough_override": "default"},
					},
				},
			},
			wantErr: "unsupported provider",
		},
		{
			name: "invalid profile id",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					"alt": {
						Port:   11436,
						Logins: map[string]string{"antigravity": "../escape"},
					},
				},
			},
			wantErr: "profile ID",
		},
		{
			name: "uppercase profile id",
			adapter: AdapterConfig{
				Listeners: map[string]AdapterListenerConfig{
					"alt": {
						Port:   11436,
						Logins: map[string]string{"codex": "Work"},
					},
				},
			},
			wantErr: "profile ID",
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()

				cfg := tc.adapter

				err := applyAdapterListenerDefaultsAndValidate(&cfg)
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErr)
				}

				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
				}
			},
		)
	}
}

func TestClassifyConfigChangeCustomAdapterListeners(t *testing.T) {
	t.Parallel()

	withListener := func() Config {
		cfg := minimalConfig()
		cfg.Adapter.Listeners = map[string]AdapterListenerConfig{
			"alt": {
				Port:    11436,
				Surface: AdapterIngressOpenAI,
				Logins:  map[string]string{"antigravity": "personal"},
			},
		}

		return cfg
	}

	cases := []struct {
		name string
		old  Config
		next Config
		want Route
	}{
		{
			name: "add custom listener",
			old:  minimalConfig(),
			next: withListener(),
			want: RouteRebind,
		},
		{
			name: "remove custom listener",
			old:  withListener(),
			next: minimalConfig(),
			want: RouteRebind,
		},
		{
			name: "rename custom listener",
			old:  withListener(),
			next: func() Config {
				cfg := minimalConfig()
				cfg.Adapter.Listeners = map[string]AdapterListenerConfig{
					"renamed": {
						Port:    11436,
						Surface: AdapterIngressOpenAI,
						Logins:  map[string]string{"antigravity": "personal"},
					},
				}

				return cfg
			}(),
			want: RouteRebind,
		},
		{
			name: "change custom listener port",
			old:  withListener(),
			next: func() Config {
				cfg := withListener()
				cfg.Adapter.Listeners["alt"] = AdapterListenerConfig{
					Port:    11437,
					Surface: AdapterIngressOpenAI,
					Logins:  map[string]string{"antigravity": "personal"},
				}

				return cfg
			}(),
			want: RouteRebind,
		},
		{
			name: "change custom listener surface",
			old:  withListener(),
			next: func() Config {
				cfg := withListener()
				cfg.Adapter.Listeners["alt"] = AdapterListenerConfig{
					Port:    11436,
					Surface: AdapterIngressCursor,
					Logins:  map[string]string{"antigravity": "personal"},
				}

				return cfg
			}(),
			want: RouteReload,
		},
		{
			name: "change custom listener login profile",
			old:  withListener(),
			next: func() Config {
				cfg := withListener()
				cfg.Adapter.Listeners["alt"] = AdapterListenerConfig{
					Port:    11436,
					Surface: AdapterIngressOpenAI,
					Logins:  map[string]string{"antigravity": "work"},
				}

				return cfg
			}(),
			want: RouteReload,
		},
	}

	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()

				if got := ClassifyConfigChange(tc.old, tc.next); got != tc.want {
					t.Errorf("ClassifyConfigChange(%s) = %v, want %v", tc.name, got, tc.want)
				}
			},
		)
	}
}
