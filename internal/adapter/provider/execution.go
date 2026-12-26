package provider

import (
	"context"

	"goodkind.io/clyde/internal/adapter/resolver"
)

// Execution runs a request after a provider has validated and built it.
// Only the provider needs to know the prepared request's type.
type Execution func(context.Context, EventWriter) (Result, error)

// Preparer builds requests before the adapter commits response headers.
type Preparer interface {
	PrepareExecution(ctx context.Context, req resolver.ResolvedRequest) (Execution, error)
}
