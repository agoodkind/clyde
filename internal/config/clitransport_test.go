package config

import (
	"strings"
	"testing"
	"time"
)

func TestCodexTransport(t *testing.T) {
	t.Parallel()

	var defaults AdapterCodex
	if defaults.ResolvedTransport() != AdapterTransportUpstream {
		t.Fatal("Codex must use upstream by default")
	}

	dir := t.TempDir()
	writeModelConfig(
		t,
		dir,
		`
[adapter.codex]
enabled = true
transport = "CLI"
[adapter.codex.cli]
binary = "local-codex"
max_workers = 2
turn_timeout = "25s"
`,
	)
	cfg, err := loadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}

	got := cfg.Adapter.Codex
	if got.ResolvedTransport() != AdapterTransportCLI || got.CLI.Binary != "local-codex" ||
		got.CLI.ResolvedMaxWorkers() != 2 || got.CLI.ResolvedTurnTimeout() != 25*time.Second {
		t.Fatal("Codex did not use the configured CLI worker settings")
	}

	invalid := t.TempDir()
	writeModelConfig(t, invalid, "[adapter.codex]\ntransport = \"unknown\"")
	if _, err := loadConfig(invalid); err == nil ||
		!strings.Contains(err.Error(), "adapter.codex.transport") {
		t.Fatalf("expected a Codex transport configuration error, got %v", err)
	}
}

func TestLoadAntigravityCLITransportConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	raw := `
[adapter.antigravity]
enabled = true
transport = "cli"

[adapter.antigravity.cli]
binary = "/usr/local/bin/agy"
args = ["--disable-telemetry"]
app_data_dir = "/tmp/agy-profile-1"
turn_timeout = "45s"
max_workers = 2
`
	writeModelConfig(t, dir, raw)

	cfg, err := loadConfig(dir)
	if err != nil {
		t.Fatalf("Load CLI transport config: %v", err)
	}

	got := cfg.Adapter.Antigravity
	if got.ResolvedTransport() != AdapterTransportCLI {
		t.Fatalf("ResolvedTransport = %q, want %q", got.ResolvedTransport(), AdapterTransportCLI)
	}

	if got.CLI.ResolvedBinary("agy") != "/usr/local/bin/agy" {
		t.Fatalf("ResolvedBinary = %q, want /usr/local/bin/agy", got.CLI.ResolvedBinary("agy"))
	}

	if got.CLI.ResolvedTurnTimeout() != 45*time.Second {
		t.Fatalf("ResolvedTurnTimeout = %v, want 45s", got.CLI.ResolvedTurnTimeout())
	}

	if got.CLI.ResolvedMaxWorkers() != 2 {
		t.Fatalf("ResolvedMaxWorkers = %d, want 2", got.CLI.ResolvedMaxWorkers())
	}

	if len(got.CLI.Args) != 1 || got.CLI.Args[0] != "--disable-telemetry" {
		t.Fatalf("Args = %v, want [--disable-telemetry]", got.CLI.Args)
	}
}

func TestLoadAntigravityCLITransportDefaultsAndValidation(t *testing.T) {
	t.Parallel()

	var defaults AdapterCLITransportConfig
	if defaults.ResolvedBinary("agy") != "agy" {
		t.Fatalf("default binary = %q, want agy", defaults.ResolvedBinary("agy"))
	}

	if defaults.ResolvedTurnTimeout() != 120*time.Second {
		t.Fatalf("default turn timeout = %v, want 120s", defaults.ResolvedTurnTimeout())
	}

	if defaults.ResolvedMaxWorkers() != 1 {
		t.Fatalf("default max workers = %d, want 1", defaults.ResolvedMaxWorkers())
	}

	dir := t.TempDir()
	raw := `
[adapter.antigravity]
enabled = true
transport = "ssh"
`
	writeModelConfig(t, dir, raw)

	_, err := loadConfig(dir)
	if err == nil || !strings.Contains(err.Error(), "unsupported transport") {
		t.Fatalf("Load invalid transport err = %v, want unsupported transport", err)
	}
}
