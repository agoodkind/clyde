package authprofile

import "context"

type ingressPortContextKey int

const (
	ingressPortKey ingressPortContextKey = 1
	maxTCPPort     int                   = 65535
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
