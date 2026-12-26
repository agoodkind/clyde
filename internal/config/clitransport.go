package config

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// ErrUnsupportedTransport reports an unrecognized adapter transport mode.
var ErrUnsupportedTransport = errors.New("unsupported transport")

// AdapterTransportMode selects how an adapter provider executes requests.
type AdapterTransportMode string

const (
	// AdapterTransportUpstream sends requests directly to the provider's cloud API.
	AdapterTransportUpstream AdapterTransportMode = "upstream"
	// AdapterTransportCLI executes requests through the provider's local CLI.
	AdapterTransportCLI AdapterTransportMode = "cli"

	defaultCLITurnTimeout = 120 * time.Second
	defaultCLIMaxWorkers  = 1
)

// AdapterCLITransportConfig configures a local provider CLI backend.
type AdapterCLITransportConfig struct {
	// Binary overrides the executable name or path for the provider CLI.
	Binary string `json:"binary,omitempty" toml:"binary,omitempty"`
	// Args appends extra command-line arguments when starting the CLI worker.
	Args []string `json:"args,omitempty" toml:"args,omitempty"`
	// AppDataDir lets drivers reject legacy profile overrides with an actionable error.
	AppDataDir string `json:"appDataDir,omitempty" toml:"app_data_dir,omitempty"`
	// TurnTimeout bounds how long Clyde waits for one CLI turn.
	TurnTimeout Duration `json:"turnTimeout,omitempty" toml:"turn_timeout,omitempty"`
	// MaxWorkers sets the maximum number of concurrent CLI worker processes.
	MaxWorkers int `json:"maxWorkers,omitempty" toml:"max_workers,omitempty"`
}

// ValidateTransportMode checks that mode is empty, "upstream", or "cli".
//
// Invalid transport names fail loudly during configuration loading.
//
// Results:
//   - error: nil when valid, or ErrUnsupportedTransport.
func ValidateTransportMode(field string, mode AdapterTransportMode) error {
	normalized := AdapterTransportMode(strings.ToLower(strings.TrimSpace(string(mode))))
	switch normalized {
	case "", AdapterTransportUpstream, AdapterTransportCLI:
		return nil
	default:
		slog.Warn(
			"config.transport.invalid",
			"field",
			field,
			"mode",
			mode,
			"err",
			ErrUnsupportedTransport,
		)

		return fmt.Errorf(
			"%s: %w %q (supported: %q, %q)",
			field,
			ErrUnsupportedTransport,
			mode,
			AdapterTransportUpstream,
			AdapterTransportCLI,
		)
	}
}

// ResolveTransportMode normalizes mode and defaults empty values.
//
// Callers choose between direct cloud requests and a local CLI. Empty or
// unrecognized values resolve to AdapterTransportUpstream, while "cli"
// (case-insensitive) resolves to AdapterTransportCLI.
//
// Example output for "cli":
//
//	cli
//
// Results:
//   - mode: AdapterTransportCLI for "cli", else AdapterTransportUpstream.
func ResolveTransportMode(mode AdapterTransportMode) AdapterTransportMode {
	trimmed := strings.ToLower(strings.TrimSpace(string(mode)))
	if AdapterTransportMode(trimmed) == AdapterTransportCLI {
		return AdapterTransportCLI
	}

	return AdapterTransportUpstream
}

// ResolvedBinary returns the configured binary path or fallback when unset.
//
// Leading and trailing whitespace is trimmed before checking for emptiness.
//
// Results:
//   - binary: trimmed configured executable path, or fallback when empty.
func (cfg AdapterCLITransportConfig) ResolvedBinary(fallback string) string {
	trimmed := strings.TrimSpace(cfg.Binary)
	if trimmed == "" {
		return fallback
	}

	return trimmed
}

// ResolvedTurnTimeout returns the configured turn timeout or 120 seconds.
//
// Non-positive values fall back to the default turn timeout.
//
// Results:
//   - timeout: positive duration used to bound CLI turn execution.
func (cfg AdapterCLITransportConfig) ResolvedTurnTimeout() time.Duration {
	if cfg.TurnTimeout.AsDuration() > 0 {
		return cfg.TurnTimeout.AsDuration()
	}

	return defaultCLITurnTimeout
}

// ResolvedMaxWorkers returns the configured worker limit or 1 when unset.
//
// Non-positive values fall back to a single worker process.
//
// Results:
//   - workers: positive worker count limit.
func (cfg AdapterCLITransportConfig) ResolvedMaxWorkers() int {
	if cfg.MaxWorkers > 0 {
		return cfg.MaxWorkers
	}

	return defaultCLIMaxWorkers
}
