package config

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"goodkind.io/clyde/internal/authprofile"
)

var (
	errAdapterLoginPoolReservedName     = errors.New(`login pool name cannot be "default"`)
	errAdapterLoginPoolProfilesEmpty    = errors.New("login pool profiles must be non-empty")
	errAdapterLoginPoolDuplicateMember  = errors.New("login pool contains duplicate profile")
	errAdapterLoginPoolNestedRef        = errors.New("login pool cannot reference another pool")
	errAdapterLoginPoolProviderMismatch = errors.New(
		"listener login references pool declared for a different provider",
	)
)

// AdapterLoginPoolConfig configures one named [adapter.login_pools.<name>]
// entry.
type AdapterLoginPoolConfig struct {
	// Provider identifies the adapter provider this pool serves
	// ("antigravity", "anthropic", or "codex").
	Provider string `json:"provider" toml:"provider"`
	// Profiles lists login profile IDs in strict priority order.
	Profiles []string `json:"profiles" toml:"profiles"`
}

func validateAdapterLoginPools(adapter *AdapterConfig) error {
	if adapter == nil || len(adapter.LoginPools) == 0 {
		return nil
	}

	poolNames := make([]string, 0, len(adapter.LoginPools))
	for name := range adapter.LoginPools {
		poolNames = append(poolNames, name)
	}

	slices.Sort(poolNames)

	poolsByProvider := make(map[string]map[string]bool)

	for _, name := range poolNames {
		pool := adapter.LoginPools[name]
		if err := validateSingleAdapterLoginPool(name, pool); err != nil {
			return err
		}

		if poolsByProvider[pool.Provider] == nil {
			poolsByProvider[pool.Provider] = make(map[string]bool)
		}

		poolsByProvider[pool.Provider][name] = true
	}

	for _, name := range poolNames {
		pool := adapter.LoginPools[name]
		providerPools := poolsByProvider[pool.Provider]

		for _, member := range pool.Profiles {
			if providerPools[member] {
				slog.Warn(
					"config.adapter_login_pools.nested_reference",
					"concern",
					"config",
					"pool",
					name,
					"provider",
					pool.Provider,
					"member",
					member,
				)

				return fmt.Errorf(
					"adapter.login_pools.%s.profiles member %q: %w",
					name,
					member,
					errAdapterLoginPoolNestedRef,
				)
			}
		}
	}

	return nil
}

func validateSingleAdapterLoginPool(name string, pool AdapterLoginPoolConfig) error {
	parsedName, err := authprofile.ParseProfileID(name)
	if err != nil {
		slog.Warn(
			"config.adapter_login_pools.invalid_name",
			"concern",
			"config",
			"pool",
			name,
			"err",
			err,
		)

		return fmt.Errorf("adapter.login_pools.%q: %w", name, err)
	}

	if parsedName == authprofile.DefaultProfile {
		slog.Warn("config.adapter_login_pools.reserved_name", "concern", "config", "pool", name)

		return fmt.Errorf("adapter.login_pools.%s: %w", name, errAdapterLoginPoolReservedName)
	}

	providerField := "adapter.login_pools." + name + ".provider"
	if err := validateSupportedLoginProvider(providerField, pool.Provider); err != nil {
		return err
	}

	if len(pool.Profiles) == 0 {
		slog.Warn("config.adapter_login_pools.empty_profiles", "concern", "config", "pool", name)

		return fmt.Errorf(
			"adapter.login_pools.%s.profiles: %w",
			name,
			errAdapterLoginPoolProfilesEmpty,
		)
	}

	seen := make(map[authprofile.ProfileID]bool, len(pool.Profiles))

	for _, rawProfile := range pool.Profiles {
		parsedProfile, parseErr := authprofile.ParseProfileID(rawProfile)
		if parseErr != nil {
			slog.Warn(
				"config.adapter_login_pools.invalid_profile",
				"concern",
				"config",
				"pool",
				name,
				"profile",
				rawProfile,
				"err",
				parseErr,
			)

			return fmt.Errorf("adapter.login_pools.%s.profiles[%q]: %w", name, rawProfile, parseErr)
		}

		if seen[parsedProfile] {
			slog.Warn(
				"config.adapter_login_pools.duplicate_profile",
				"concern",
				"config",
				"pool",
				name,
				"profile",
				parsedProfile,
			)

			return fmt.Errorf(
				"adapter.login_pools.%s.profiles[%q]: %w",
				name,
				parsedProfile,
				errAdapterLoginPoolDuplicateMember,
			)
		}

		seen[parsedProfile] = true
	}

	return nil
}

func validateSupportedLoginProvider(fieldPath string, provider string) error {
	switch AdapterModelProvider(provider) {
	case AdapterModelProviderAntigravity,
		AdapterModelProviderAnthropic,
		AdapterModelProviderCodex:
		return nil
	case AdapterModelProviderPassthroughOverride:
		slog.Warn(
			"config.adapter_login_pools.unsupported_provider",
			"concern",
			"config",
			"field",
			fieldPath,
			"provider",
			provider,
		)

		return fmt.Errorf(
			"%s references %q: %w",
			fieldPath,
			provider,
			errAdapterListenerProviderUnsupported,
		)
	default:
		slog.Warn(
			"config.adapter_login_pools.unsupported_provider",
			"concern",
			"config",
			"field",
			fieldPath,
			"provider",
			provider,
		)

		return fmt.Errorf(
			"%s references %q: %w",
			fieldPath,
			provider,
			errAdapterListenerProviderUnsupported,
		)
	}
}

// ResolveListenerProfiles expands a listener's login binding for provider into
// an ordered slice of validated login profile IDs.
//
// When the listener's binding matches a declared login pool for provider,
// ResolveListenerProfiles returns that pool's ordered profile IDs. Otherwise
// it validates and returns the single direct profile ID.
//
// Results:
//   - profiles: non-empty ordered slice of validated ProfileIDs.
//   - error: missing binding, provider mismatch, or invalid profile ID.
func ResolveListenerProfiles(
	adapter AdapterConfig,
	listener AdapterListenerConfig,
	provider string,
) ([]authprofile.ProfileID, error) {
	ref, exists := listener.Logins[provider]
	if !exists {
		slog.Warn(
			"config.adapter_login_pools.listener_provider_missing",
			"concern",
			"config",
			"provider",
			provider,
		)

		return nil, fmt.Errorf(
			"listener login for provider %q: %w",
			provider,
			errAdapterListenerLoginsEmpty,
		)
	}

	if pool, isPool := adapter.LoginPools[ref]; isPool {
		return resolvePoolProfiles(ref, provider, pool)
	}

	parsed, err := authprofile.ParseProfileID(ref)
	if err != nil {
		slog.Warn(
			"config.adapter_login_pools.invalid_profile",
			"concern",
			"config",
			"provider",
			provider,
			"profile",
			ref,
			"err",
			err,
		)

		return nil, fmt.Errorf("listener login %q for provider %q: %w", ref, provider, err)
	}

	return []authprofile.ProfileID{parsed}, nil
}

func resolvePoolProfiles(
	poolName string,
	provider string,
	pool AdapterLoginPoolConfig,
) ([]authprofile.ProfileID, error) {
	if pool.Provider != provider {
		slog.Warn(
			"config.adapter_login_pools.provider_mismatch",
			"concern",
			"config",
			"pool",
			poolName,
			"provider",
			provider,
			"pool_provider",
			pool.Provider,
		)

		return nil, fmt.Errorf(
			"login %q for provider %q references pool for %q: %w",
			poolName,
			provider,
			pool.Provider,
			errAdapterLoginPoolProviderMismatch,
		)
	}

	if len(pool.Profiles) == 0 {
		slog.Warn(
			"config.adapter_login_pools.empty_profiles",
			"concern",
			"config",
			"pool",
			poolName,
		)

		return nil, fmt.Errorf(
			"adapter.login_pools.%s.profiles: %w",
			poolName,
			errAdapterLoginPoolProfilesEmpty,
		)
	}

	resolved := make([]authprofile.ProfileID, 0, len(pool.Profiles))

	for _, rawProfile := range pool.Profiles {
		parsed, err := authprofile.ParseProfileID(rawProfile)
		if err != nil {
			slog.Warn(
				"config.adapter_login_pools.invalid_profile",
				"concern",
				"config",
				"pool",
				poolName,
				"profile",
				rawProfile,
				"err",
				err,
			)

			return nil, fmt.Errorf(
				"adapter.login_pools.%s.profiles[%q]: %w",
				poolName,
				rawProfile,
				err,
			)
		}

		resolved = append(resolved, parsed)
	}

	return resolved, nil
}
