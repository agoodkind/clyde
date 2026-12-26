package clitransport

import (
	"context"
	"errors"
	"sync"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
)

// ErrDriverNotRegistered reports that no CLI driver is registered for the
// requested provider identifier.
var ErrDriverNotRegistered = errors.New("clitransport: driver not registered")

// Capabilities reports which OpenAI request controls a CLI driver honors.
type Capabilities struct {
	SupportsTemperature     bool
	SupportsTopP            bool
	SupportsMaxOutputTokens bool
	SupportsStopSequences   bool
	SupportsResponseFormat  bool
	SupportsToolChoice      bool
	SupportsImages          bool
	SupportsAudio           bool
}

// Driver is the provider-neutral interface implemented by each local CLI
// backend (such as agy acp or codex app-server).
type Driver interface {
	provider.Provider

	// Capabilities returns the set of OpenAI request fields this CLI driver
	// honors directly.
	Capabilities() Capabilities

	// Close drains active sessions and terminates child CLI processes.
	Close(ctx context.Context) error
}

// Registry stores CLI drivers keyed by provider identifier.
type Registry struct {
	mu      sync.RWMutex
	drivers map[resolver.ProviderID]Driver
}

// NewRegistry creates an empty CLI driver registry.
//
// Providers register themselves at daemon startup so the adapter can look up
// CLI backends without importing vendor CLI packages.
//
// Results:
//   - registry: concurrency-safe Registry ready for Register and Lookup calls.
func NewRegistry() *Registry {
	return &Registry{
		mu:      sync.RWMutex{},
		drivers: make(map[resolver.ProviderID]Driver),
	}
}

// Register attaches driver under its ProviderID.
//
// Re-registering the same provider replaces the previous entry.
//
// Results:
//   - none: stores driver in the registry map.
func (r *Registry) Register(driver Driver) {
	if r == nil || driver == nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.drivers[driver.ID()] = driver
}

// Capabilities returns the registered CLI driver's declared capabilities for
// providerID.
//
// Missing entries return ErrDriverNotRegistered so callers fail loudly.
//
// Example output for a registered Antigravity CLI driver:
//
//	Capabilities{SupportsImages: true, SupportsAudio: true}
//
// Results:
//   - caps: declared Capabilities of the registered CLI driver.
//   - error: ErrDriverNotRegistered when providerID has no driver.
func (r *Registry) Capabilities(providerID resolver.ProviderID) (Capabilities, error) {
	if r == nil {
		return Capabilities{}, ErrDriverNotRegistered
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	driver, ok := r.drivers[providerID]
	if !ok {
		return Capabilities{}, ErrDriverNotRegistered
	}

	return driver.Capabilities(), nil
}
