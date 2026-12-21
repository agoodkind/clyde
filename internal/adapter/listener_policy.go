package adapter

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"

	adaptermodel "goodkind.io/clyde/internal/adapter/model"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
)

// NamedListenerAddr pairs one configured custom adapter listener name with
// its resolved host:port bind address.
type NamedListenerAddr struct {
	Name string
	Port int
	Addr string
}

type listenerPolicy struct {
	surface          adapterresolver.IngressSurface
	allowedProviders map[adapterresolver.ProviderID]bool
}

func buildListenerPolicies(
	listeners map[string]config.AdapterListenerConfig,
) map[int]listenerPolicy {
	if len(listeners) == 0 {
		return nil
	}

	policies := make(map[int]listenerPolicy, len(listeners))
	for _, listener := range listeners {
		surface := adapterresolver.IngressOpenAI
		if listener.EffectiveSurface() == config.AdapterIngressCursor {
			surface = adapterresolver.IngressCursor
		}

		allowed := make(map[adapterresolver.ProviderID]bool, len(listener.Logins))
		for rawProvider := range listener.Logins {
			allowed[adapterresolver.ProviderID(rawProvider)] = true
		}

		policies[listener.Port] = listenerPolicy{
			surface:          surface,
			allowedProviders: allowed,
		}
	}

	return policies
}

// CustomListenerAddrs returns the resolved host:port bind addresses for all
// configured [config.AdapterConfig.Listeners] entries, sorted by listener name.
//
// The daemon calls this helper at startup so custom listeners reuse the same
// host normalization and default loopback address as the primary listener.
//
// Results:
//   - addrs: sorted slice of listener names, ports, and host:port strings.
func (s *Server) CustomListenerAddrs() []NamedListenerAddr {
	if s == nil || len(s.cfg.Listeners) == 0 {
		return nil
	}

	names := make([]string, 0, len(s.cfg.Listeners))
	for name := range s.cfg.Listeners {
		names = append(names, name)
	}

	slices.Sort(names)

	host := s.cfg.Host
	if host == "" {
		host = DefaultHost
	}

	normalizedHost := normalizeListenHost(host)

	addrs := make([]NamedListenerAddr, 0, len(names))
	for _, name := range names {
		listener := s.cfg.Listeners[name]
		addrs = append(
			addrs,
			NamedListenerAddr{
				Name: name,
				Port: listener.Port,
				Addr: net.JoinHostPort(normalizedHost, strconv.Itoa(listener.Port)),
			},
		)
	}

	return addrs
}

func (s *Server) ingressLabelForPort(localPort int) string {
	if s != nil {
		if policy, ok := s.portPolicies[localPort]; ok {
			return string(policy.surface)
		}

		return ingressLabelForPort(s.cfg.CursorIngressPort, localPort)
	}

	return ingressLabelForPort(0, localPort)
}

func (s *Server) allowsProvider(
	ctx context.Context,
	provider adapterresolver.ProviderID,
) bool {
	if s == nil || len(s.portPolicies) == 0 {
		return true
	}

	port, hasPort := authprofile.IngressPortFromContext(ctx)
	if !hasPort {
		return true
	}

	policy, isCustom := s.portPolicies[port]
	if !isCustom {
		return true
	}

	return policy.allowedProviders[provider]
}

func (s *Server) ensureProviderAllowed(
	ctx context.Context,
	provider adapterresolver.ProviderID,
) *adapterError {
	if s.allowsProvider(ctx, provider) {
		return nil
	}

	port, _ := authprofile.IngressPortFromContext(ctx)
	aerr := newAdapterError(
		adapterErrorUnsupportedBackend,
		fmt.Sprintf("provider %q is not exposed on adapter port %d", provider, port),
	)
	aerr.Provider = provider.String()

	return aerr
}

func (s *Server) filterModelsForContext(
	ctx context.Context,
	entries []adaptermodel.ResolvedAlias,
) []adaptermodel.ResolvedAlias {
	if s == nil || len(s.portPolicies) == 0 {
		return entries
	}

	port, hasPort := authprofile.IngressPortFromContext(ctx)
	if !hasPort {
		return entries
	}

	policy, isCustom := s.portPolicies[port]
	if !isCustom {
		return entries
	}

	filtered := make([]adaptermodel.ResolvedAlias, 0, len(entries))
	for _, entry := range entries {
		if policy.allowedProviders[entry.Backend] {
			filtered = append(filtered, entry)
		}
	}

	return filtered
}
