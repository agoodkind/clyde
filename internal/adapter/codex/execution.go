package codex

import (
	"context"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
)

// TrackedProvider registers direct requests for graceful shutdown.
type TrackedProvider struct {
	*Provider

	Recovery    *RawResponsesCompactionV2Registry
	Splitter    func() CompactionSplitter
	TrackNative func(ctx context.Context, requestID string) (context.Context, func(string))
	Track       func(ctx context.Context, requestID, endpoint string) (
		context.Context,
		func(string),
	)
}

// PrepareExecution builds a Responses request before starting network activity.
//
// The returned function registers each attempt under the original request ID.
//
// Example input:
//
//	resolver.ResolvedRequest{RequestID: "req-42", Model: "example"}
//
// Results:
//   - execution: a function that sends the prepared request and writes events.
//   - error: a failure to build the request.
func (p *TrackedProvider) PrepareExecution(
	_ context.Context,
	req resolver.ResolvedRequest,
) (provider.Execution, error) {
	prepared, err := p.Prepare(req)
	if err != nil {
		return nil, err
	}

	return func(ctx context.Context, writer provider.EventWriter) (provider.Result, error) {
		ctx, release := p.Track(ctx, req.RequestID, WebsocketURL(p.cfg.BaseURL))
		defer release("codex.request.done")

		return p.ExecutePrepared(ctx, prepared, writer)
	}, nil
}

// Execute prepares a direct request and writes its response events.
//
// The daemon tracks the request until the last attempt finishes.
//
// Example output:
//
//	provider.Result{FinishReason: "stop", UpstreamResponseID: "resp_42"}
//
// Results:
//   - result: the provider's usage and completion details.
//   - error: a preparation, execution or event delivery failure.
func (p *TrackedProvider) Execute(
	ctx context.Context,
	req resolver.ResolvedRequest,
	writer provider.EventWriter,
) (provider.Result, error) {
	run, err := p.PrepareExecution(ctx, req)
	if err != nil {
		return provider.Result{}, err
	}

	return run(ctx, writer)
}
