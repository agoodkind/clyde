package config

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"goodkind.io/clyde/internal/authprofile"
)

const (
	defaultAdapterPort          = 11434
	defaultAdapterListenerCount = 2
	maxAdapterTCPPort           = 65535
)

var (
	errInvalidAdapterListenerName = errors.New(
		"invalid listener name; listener names must be non-empty without surrounding whitespace",
	)
	errAdapterListenerPortRange           = errors.New("listener port out of range")
	errAdapterListenerPortDuplicate       = errors.New("listener port duplicates existing listener")
	errAdapterListenerSurface             = errors.New("unsupported listener surface")
	errAdapterListenerLoginsEmpty         = errors.New("listener logins must be non-empty")
	errAdapterListenerProviderUnsupported = errors.New("unsupported provider")
)

// AdapterListenerConfig configures one named [adapter.listeners.<name>] port.
type AdapterListenerConfig struct {
	// Port is the required TCP port in the 1..65535 range. It must be unique
	// across adapter.port, adapter.cursor_ingress_port, and every named
	// listener.
	Port int `json:"port" toml:"port"`
	// Surface selects the ingress contract ("openai" or "cursor"). An empty
	// value defaults to "openai".
	Surface AdapterIngressSurface `json:"surface,omitempty" toml:"surface,omitempty"`
	// Logins maps each exposed provider key ("antigravity", "anthropic", or
	// "codex") to one validated authprofile.ProfileID.
	Logins map[string]string `json:"logins" toml:"logins"`
}

// EffectiveSurface returns the configured ingress surface, defaulting an empty
// value to AdapterIngressOpenAI.
//
// Callers use this helper so programmatic configs that omit Surface behave the
// same way as TOML configs validated during load.
//
// Results:
//   - surface: AdapterIngressCursor if set, else AdapterIngressOpenAI.
func (listener AdapterListenerConfig) EffectiveSurface() AdapterIngressSurface {
	if listener.Surface == "" {
		return AdapterIngressOpenAI
	}

	return listener.Surface
}

func applyAdapterListenerDefaultsAndValidate(adapter *AdapterConfig) error {
	if adapter == nil {
		return nil
	}

	if err := validateAdapterLoginPools(adapter); err != nil {
		return err
	}

	if len(adapter.Listeners) == 0 {
		return nil
	}

	usedPorts := make(map[int]string, len(adapter.Listeners)+defaultAdapterListenerCount)

	primaryPort := adapter.Port
	if primaryPort == 0 {
		primaryPort = defaultAdapterPort
	}

	usedPorts[primaryPort] = "adapter.port"
	if adapter.CursorIngressPort > 0 {
		usedPorts[adapter.CursorIngressPort] = "adapter.cursor_ingress_port"
	}

	names := make([]string, 0, len(adapter.Listeners))
	for name := range adapter.Listeners {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		validated, err := validateSingleAdapterListener(
			name,
			adapter.Listeners[name],
			adapter.LoginPools,
			usedPorts,
		)
		if err != nil {
			return err
		}

		adapter.Listeners[name] = validated
	}

	return nil
}

func validateSingleAdapterListener(
	name string,
	listener AdapterListenerConfig,
	loginPools map[string]AdapterLoginPoolConfig,
	usedPorts map[int]string,
) (AdapterListenerConfig, error) {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name {
		slog.Warn("config.adapter_listeners.invalid_name", "concern", "config", "listener", name)

		return listener, fmt.Errorf("adapter.listeners.%q: %w", name, errInvalidAdapterListenerName)
	}

	if listener.Port <= 0 || listener.Port > maxAdapterTCPPort {
		slog.Warn(
			"config.adapter_listeners.invalid_port",
			"concern",
			"config",
			"listener",
			name,
			"port",
			listener.Port,
		)

		return listener, fmt.Errorf(
			"adapter.listeners.%s.port must be between 1 and %d, got %d: %w",
			name,
			maxAdapterTCPPort,
			listener.Port,
			errAdapterListenerPortRange,
		)
	}

	if owner, exists := usedPorts[listener.Port]; exists {
		slog.Warn(
			"config.adapter_listeners.duplicate_port",
			"concern",
			"config",
			"listener",
			name,
			"port",
			listener.Port,
			"owner",
			owner,
		)

		return listener, fmt.Errorf(
			"adapter.listeners.%s.port %d duplicates %s: %w",
			name,
			listener.Port,
			owner,
			errAdapterListenerPortDuplicate,
		)
	}

	usedPorts[listener.Port] = "adapter.listeners." + name

	surface, err := validateAdapterListenerSurface(name, listener.Surface)
	if err != nil {
		return listener, err
	}

	listener.Surface = surface
	if err := validateAdapterListenerLogins(name, listener.Logins, loginPools); err != nil {
		return listener, err
	}

	return listener, nil
}

func validateAdapterListenerSurface(
	name string,
	surface AdapterIngressSurface,
) (AdapterIngressSurface, error) {
	switch surface {
	case "", AdapterIngressOpenAI:
		return AdapterIngressOpenAI, nil
	case AdapterIngressCursor:
		return surface, nil
	case AdapterIngressAnthropic:
		slog.Warn(
			"config.adapter_listeners.unsupported_surface",
			"concern",
			"config",
			"listener",
			name,
			"surface",
			surface,
		)

		return surface, fmt.Errorf(
			"adapter.listeners.%s.surface %q must be %q or %q: %w",
			name,
			surface,
			AdapterIngressOpenAI,
			AdapterIngressCursor,
			errAdapterListenerSurface,
		)
	default:
		slog.Warn(
			"config.adapter_listeners.unsupported_surface",
			"concern",
			"config",
			"listener",
			name,
			"surface",
			surface,
		)

		return surface, fmt.Errorf(
			"adapter.listeners.%s.surface %q must be %q or %q: %w",
			name,
			surface,
			AdapterIngressOpenAI,
			AdapterIngressCursor,
			errAdapterListenerSurface,
		)
	}
}

func validateAdapterListenerLogins(
	name string,
	logins map[string]string,
	loginPools map[string]AdapterLoginPoolConfig,
) error {
	if len(logins) == 0 {
		return fmt.Errorf("adapter.listeners.%s.logins: %w", name, errAdapterListenerLoginsEmpty)
	}

	providers := make([]string, 0, len(logins))
	for provider := range logins {
		providers = append(providers, provider)
	}

	slices.Sort(providers)

	for _, provider := range providers {
		fieldPath := fmt.Sprintf("adapter.listeners.%s.logins.%s", name, provider)
		if err := validateSupportedLoginProvider(fieldPath, provider); err != nil {
			return err
		}

		ref := logins[provider]
		if pool, isPool := loginPools[ref]; isPool {
			if pool.Provider != provider {
				slog.Warn(
					"config.adapter_listeners.pool_provider_mismatch",
					"concern",
					"config",
					"listener",
					name,
					"provider",
					provider,
					"pool",
					ref,
					"pool_provider",
					pool.Provider,
				)

				return fmt.Errorf(
					"%s references pool %q (provider %q): %w",
					fieldPath,
					ref,
					pool.Provider,
					errAdapterLoginPoolProviderMismatch,
				)
			}

			continue
		}

		if _, err := authprofile.ParseProfileID(ref); err != nil {
			slog.Warn(
				"config.adapter_listeners.profile_invalid",
				"concern",
				"config",
				"listener",
				name,
				"provider",
				provider,
				"err",
				err,
			)

			return fmt.Errorf("%s: %w", fieldPath, err)
		}
	}

	return nil
}
