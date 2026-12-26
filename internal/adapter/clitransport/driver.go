package clitransport

import (
	"context"

	"goodkind.io/clyde/internal/adapter/compat"
	"goodkind.io/clyde/internal/adapter/provider"
)

// Driver is the provider-neutral interface implemented by each local CLI
// backend (such as agy acp or codex app-server).
type Driver interface {
	provider.Provider

	// Capabilities returns the set of OpenAI request fields this CLI driver
	// honors directly.
	Capabilities() compat.CLICapabilities

	// Close drains active sessions and terminates child CLI processes.
	Close(ctx context.Context) error
}
