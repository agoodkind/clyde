package anthropic

import (
	"context"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
)

// PrepareExecution builds a Messages request before the first response event.
//
// The returned function uses the original request ID during execution.
//
// Example input:
//
//	resolver.ResolvedRequest{RequestID: "req-42", Model: "example"}
//
// Results:
//   - execution: a function that sends the prepared request and writes events.
//   - error: a failure to build the request.
func (p *Provider) PrepareExecution(
	ctx context.Context,
	req resolver.ResolvedRequest,
) (provider.Execution, error) {
	prepared, err := p.Prepare(WithRequestID(ctx, req.RequestID), req)
	if err != nil {
		return nil, err
	}

	return func(ctx context.Context, w provider.EventWriter) (provider.Result, error) {
		return p.ExecutePrepared(WithRequestID(ctx, req.RequestID), prepared, w)
	}, nil
}
