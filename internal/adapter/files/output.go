package files

import "context"

type outputStoreKey struct{}

// WithOutputStore permits generated files for an authenticated request.
//
// Callers supply the same storage that serves downloads.
//
// Results:
//   - context: request with a private output store.
func WithOutputStore(ctx context.Context, store Store) context.Context {
	return context.WithValue(ctx, outputStoreKey{}, store)
}

// OutputStore looks up the authenticated request's destination.
//
// Providers must reject generated media if this lookup fails.
//
// Results:
//   - store and ok: destination and whether the request allows uploads.
func OutputStore(ctx context.Context) (Store, bool) {
	store, ok := ctx.Value(outputStoreKey{}).(Store)

	return store, ok && store.Dir != ""
}
