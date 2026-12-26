package config

import (
	"strings"
	"testing"
	"time"
)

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
tool_wait_timeout = "2m"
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

	if got.CLI.ResolvedToolWaitTimeout() != 2*time.Minute {
		t.Fatalf("ResolvedToolWaitTimeout = %v, want 2m", got.CLI.ResolvedToolWaitTimeout())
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

	if defaults.ResolvedToolWaitTimeout() != 5*time.Minute {
		t.Fatalf("default tool wait timeout = %v, want 5m", defaults.ResolvedToolWaitTimeout())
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
