package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"

	"goodkind.io/clyde/internal/adapter"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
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
	listeners map[string]config.AdapterListenerConfig,
) (map[int]map[authprofile.ProviderKey][]authprofile.ProfileID, error) {
	if len(listeners) == 0 {
		return nil, nil
	}

	portLogins := make(map[int]map[authprofile.ProviderKey][]authprofile.ProfileID, len(listeners))
	for name, listener := range listeners {
		bindings := make(map[authprofile.ProviderKey][]authprofile.ProfileID, len(listener.Logins))
		for rawProvider, rawProfile := range listener.Logins {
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

			profile, err := authprofile.ParseProfileID(rawProfile)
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

			bindings[provider] = []authprofile.ProfileID{profile}
		}

		portLogins[listener.Port] = bindings
	}

	return portLogins, nil
}
