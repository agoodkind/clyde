package authprofile

import "context"

type ingressPortContextKey int

const (
	ingressPortKey     ingressPortContextKey = 1
	profileOverrideKey ingressPortContextKey = 2
	hasFallbackKey     ingressPortContextKey = 3
	maxTCPPort         int                   = 65535
)

// WithIngressPort attaches the accepted local TCP port to a context.
//
// Adapter connection hooks stamp this value so downstream auth dispatch and
// model filtering know which listener port accepted the request. Invalid
// port numbers outside 1..65535 leave the context unchanged.
//
// Results:
//   - derived: context containing port when port is valid, or ctx unchanged.
func WithIngressPort(ctx context.Context, port int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}

	if !isValidPort(port) {
		return ctx
	}

	return context.WithValue(ctx, ingressPortKey, port)
}

// IngressPortFromContext reads the accepted local TCP port from ctx.
//
// Requests handled outside a real TCP listener return zero and false so
// unit tests and direct handlers resolve default login profiles cleanly.
//
// Results:
//   - port: accepted local TCP port when present and valid, or zero.
//   - ok: true when ctx carried a valid ingress port.
func IngressPortFromContext(ctx context.Context) (int, bool) {
	if ctx == nil {
		return 0, false
	}

	port, ok := ctx.Value(ingressPortKey).(int)
	if !ok || !isValidPort(port) {
		return 0, false
	}

	return port, true
}

func isValidPort(port int) bool {
	return port > 0 && port <= maxTCPPort
}

// WithProfileOverride pins one login profile ID for a single provider attempt.
//
// Invalid profile IDs leave ctx unchanged.
//
// Results:
//   - derived: context containing the validated profile override.
func WithProfileOverride(ctx context.Context, profile ProfileID) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}

	parsed, err := ParseProfileID(profile.String())
	if err != nil {
		return ctx
	}

	return context.WithValue(ctx, profileOverrideKey, parsed)
}

// ProfileOverrideFromContext reads the per-attempt profile override from ctx.
//
// Results:
//   - profile: overridden ProfileID when present and valid.
//   - ok: true when ctx contains a valid profile override.
func ProfileOverrideFromContext(ctx context.Context) (ProfileID, bool) {
	if ctx == nil {
		return "", false
	}

	profile, ok := ctx.Value(profileOverrideKey).(ProfileID)
	if !ok || !profile.Valid() {
		return "", false
	}

	return profile, true
}

// WithHasFallbackProfile records whether another candidate profile remains in
// the active failover sequence after the current attempt.
//
// Provider backends can inspect this flag to skip multi-second 429 retry
// sleeps and yield immediately to the failover runner.
//
// Results:
//   - derived: context carrying the fallback availability flag.
func WithHasFallbackProfile(ctx context.Context, hasFallback bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}

	return context.WithValue(ctx, hasFallbackKey, hasFallback)
}

// HasFallbackProfileFromContext reports whether another candidate profile is
// available after the current attempt.
//
// Results:
//   - hasFallback: true when ctx marks at least one remaining fallback profile.
func HasFallbackProfileFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}

	hasFallback, ok := ctx.Value(hasFallbackKey).(bool)

	return ok && hasFallback
}
