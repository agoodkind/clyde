package provider

import (
	"context"
	"sync"

	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
)

// Dispatch identifies the execution path for the registered provider.
// The caller owns the implementation and its transport-specific operations.
type Dispatch interface {
	ProviderPath() string
}

// Route associates the active backend with its dispatch policy.
type Route struct {
	Provider

	Dispatch Dispatch
}

// Registry stores one route for each provider identity.
type Registry struct {
	mu        sync.RWMutex
	providers map[adapterresolver.ProviderID]Route
}

// NewRegistry creates an empty registry.
//
// The adapter registers each enabled provider during startup.
//
// Results:
//   - registry: the provider routes for one adapter server.
func NewRegistry() *Registry {
	return &Registry{
		providers: make(map[adapterresolver.ProviderID]Route),
		mu:        sync.RWMutex{},
	}
}

// Register installs a backend without changing its dispatch policy.
//
// Use RegisterRoute to install a policy with the first backend.
//
// Results:
//   - The next lookup selects the replacement backend.
func (r *Registry) Register(p Provider) {
	r.RegisterRoute(p, nil)
}

// RegisterRoute binds a provider and its dispatch policy in one operation.
//
// A replacement backend can reuse the policy for an existing route.
//
// Results:
//   - The registry uses the provider and policy for subsequent requests.
func (r *Registry) RegisterRoute(p Provider, dispatch Dispatch) {
	if p == nil {
		return
	}

	id := p.ID()
	if !id.Valid() {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if dispatch == nil {
		dispatch = r.providers[id].Dispatch
	}

	r.providers[id] = Route{Provider: p, Dispatch: dispatch}
}

// Lookup selects an enabled provider by ID.
//
// Callers can inspect optional capabilities directly on the backend.
//
// Results:
//   - provider: the active backend.
//   - error: ErrProviderNotRegistered when the provider is unavailable.
func (r *Registry) Lookup(id adapterresolver.ProviderID) (Provider, error) {
	route, err := r.LookupRoute(id)

	return route.Provider, err
}

// LookupRoute selects the registered backend and policy together.
//
// Both values come from the same registration, even during a replacement.
//
// Example input:
//
//	"codex"
//
// Results:
//   - route: the provider and its dispatch policy.
//   - error: ErrProviderNotRegistered when the provider is unavailable.
func (r *Registry) LookupRoute(id adapterresolver.ProviderID) (Route, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[id]
	if !ok {
		return Route{}, ErrProviderNotRegistered
	}

	return p, nil
}

// IDs lists the registered provider identities.
//
// Each provider appears once even after a replacement.
//
// Example output:
//
//	["codex", "anthropic"]
//
// Results:
//   - ids: the provider identities in unspecified order.
func (r *Registry) IDs() []adapterresolver.ProviderID {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make([]adapterresolver.ProviderID, 0, len(r.providers))
	for id := range r.providers {
		out = append(out, id)
	}

	return out
}

// ReleaseOtherRoutes tells providers when a chat uses another backend.
//
// A provider can release work that should end when the chat changes routes.
//
// Example:
//   - A chat switches providers while the previous provider still has a timer.
func (r *Registry) ReleaseOtherRoutes(
	ctx context.Context,
	current adapterresolver.ProviderID,
	chat string,
) {
	if chat == "" || r == nil {
		return
	}

	type listener interface {
		LeaveChat(ctx context.Context, chat string)
	}
	var listeners []listener
	r.mu.RLock()

	for id, backend := range r.providers {
		if target, ok := backend.Provider.(listener); ok && id != current {
			listeners = append(listeners, target)
		}
	}

	r.mu.RUnlock()

	for _, target := range listeners {
		target.LeaveChat(ctx, chat)
	}
}
