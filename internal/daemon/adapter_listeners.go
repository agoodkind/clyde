package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"

	"goodkind.io/clyde/internal/adapter"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
)

var errLoginPoolShadowsSavedProfile = errors.New(
	"login pool name collides with an existing saved profile on disk",
)

func adapterCustomListenerKey(name string) string {
	return listenerNameAdapterCustomPrefix + name
}

// hasInheritedAdapterListener reports whether any inherited listener key
// belongs to a default or custom adapter listener.
func hasInheritedAdapterListener(inherited inheritedRuntime) bool {
	if inherited.listeners[listenerNameAdapter] != nil ||
		inherited.listeners[listenerNameAdapterCursor] != nil {
		return true
	}

	for name := range inherited.listeners {
		if strings.HasPrefix(name, listenerNameAdapterCustomPrefix) {
			return true
		}
	}

	return false
}

func bindAdapterListeners(
	ctx context.Context,
	log *slog.Logger,
	server *adapter.Server,
	inheritedListeners map[string]net.Listener,
) (net.Listener, net.Listener, map[string]net.Listener, []net.Listener, error) {
	primary, err := bindOrInheritTCPListener(
		ctx,
		log,
		server.Addr(),
		inheritedListeners[listenerNameAdapter],
		listenerNameAdapter,
	)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	var cursor net.Listener
	if cursorAddr := server.CursorIngressAddr(); cursorAddr != "" {
		cursor, err = bindOrInheritTCPListener(
			ctx,
			log,
			cursorAddr,
			inheritedListeners[listenerNameAdapterCursor],
			listenerNameAdapterCursor,
		)
		if err != nil {
			_ = primary.Close()

			return nil, nil, nil, nil, err
		}
	}

	extraAddrs := server.CustomListenerAddrs()
	extraListeners := make(map[string]net.Listener, len(extraAddrs))
	closeBound := func() {
		_ = primary.Close()
		if cursor != nil {
			_ = cursor.Close()
		}

		for _, extra := range extraListeners {
			_ = extra.Close()
		}
	}

	listeners := []net.Listener{primary}
	if cursor != nil {
		listeners = append(listeners, cursor)
	}

	for _, spec := range extraAddrs {
		label := adapterCustomListenerKey(spec.Name)
		extra, bindErr := bindOrInheritTCPListener(
			ctx,
			log,
			spec.Addr,
			inheritedListeners[label],
			label,
		)
		if bindErr != nil {
			closeBound()

			return nil, nil, nil, nil, bindErr
		}

		extraListeners[spec.Name] = extra
		listeners = append(listeners, extra)
	}

	return primary, cursor, extraListeners, listeners, nil
}

func buildPortLogins(
	adapterCfg config.AdapterConfig,
	stateDir string,
) (map[int]map[authprofile.ProviderKey][]authprofile.ProfileID, error) {
	if err := validateLoginPoolOnDiskShadowing(adapterCfg.LoginPools, stateDir); err != nil {
		return nil, err
	}

	if len(adapterCfg.Listeners) == 0 {
		return nil, nil
	}

	portLogins := make(
		map[int]map[authprofile.ProviderKey][]authprofile.ProfileID,
		len(adapterCfg.Listeners),
	)

	for name, listener := range adapterCfg.Listeners {
		bindings := make(map[authprofile.ProviderKey][]authprofile.ProfileID, len(listener.Logins))

		for rawProvider := range listener.Logins {
			provider, err := authprofile.ParseProviderKey(rawProvider)
			if err != nil {
				slog.Warn(
					"daemon.authprofile.provider_key_invalid",
					"concern",
					"process.daemon.lifecycle",
					"listener",
					name,
					"provider",
					rawProvider,
					"err",
					err,
				)

				return nil, fmt.Errorf("adapter.listeners.%s.logins.%s: %w", name, rawProvider, err)
			}

			profiles, err := config.ResolveListenerProfiles(adapterCfg, listener, rawProvider)
			if err != nil {
				slog.Warn(
					"daemon.authprofile.profile_id_invalid",
					"concern",
					"process.daemon.lifecycle",
					"listener",
					name,
					"provider",
					rawProvider,
					"err",
					err,
				)

				return nil, fmt.Errorf("adapter.listeners.%s.logins.%s: %w", name, rawProvider, err)
			}

			bindings[provider] = profiles
		}

		portLogins[listener.Port] = bindings
	}

	return portLogins, nil
}

func validateLoginPoolOnDiskShadowing(
	pools map[string]config.AdapterLoginPoolConfig,
	stateDir string,
) error {
	if len(pools) == 0 || strings.TrimSpace(stateDir) == "" {
		return nil
	}

	poolNames := make([]string, 0, len(pools))
	for name := range pools {
		poolNames = append(poolNames, name)
	}

	slices.Sort(poolNames)

	savedByProvider := make(map[authprofile.ProviderKey]map[authprofile.ProfileID]bool)

	for _, poolName := range poolNames {
		pool := pools[poolName]
		provider, err := authprofile.ParseProviderKey(pool.Provider)
		if err != nil {
			slog.Warn(
				"daemon.authprofile.pool_provider_invalid",
				"concern",
				"process.daemon.lifecycle",
				"pool",
				poolName,
				"provider",
				pool.Provider,
				"err",
				err,
			)

			return fmt.Errorf("adapter.login_pools.%s.provider: %w", poolName, err)
		}

		saved, loaded := savedByProvider[provider]
		if !loaded {
			store, storeErr := authprofile.NewStore(stateDir, provider)
			if storeErr != nil {
				slog.Warn(
					"daemon.authprofile.store_open_failed",
					"concern",
					"process.daemon.lifecycle",
					"provider",
					provider.String(),
					"err",
					storeErr,
				)

				return fmt.Errorf("open profile store for %s: %w", provider, storeErr)
			}

			existing, listErr := store.List()
			if listErr != nil {
				slog.Warn(
					"daemon.authprofile.store_list_failed",
					"concern",
					"process.daemon.lifecycle",
					"provider",
					provider.String(),
					"err",
					listErr,
				)

				return fmt.Errorf("list saved profiles for %s: %w", provider, listErr)
			}

			saved = make(map[authprofile.ProfileID]bool, len(existing))
			for _, id := range existing {
				saved[id] = true
			}

			savedByProvider[provider] = saved
		}

		if saved[authprofile.ProfileID(poolName)] {
			slog.Warn(
				"daemon.authprofile.pool_shadows_saved_profile",
				"concern",
				"process.daemon.lifecycle",
				"pool",
				poolName,
				"provider",
				provider.String(),
			)

			return fmt.Errorf(
				"adapter.login_pools.%s (provider %s): %w",
				poolName,
				provider,
				errLoginPoolShadowsSavedProfile,
			)
		}
	}

	return nil
}
