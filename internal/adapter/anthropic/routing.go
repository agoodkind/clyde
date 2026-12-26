package anthropic

import (
	"context"
	"fmt"
	"net/http"

	"goodkind.io/clyde/internal/adapter/provider"
)

// RequestExecutor shares the concurrency limit between native and translated
// requests. The provider preserves native responses in their original format.
type RequestExecutor struct {
	Send      func(context.Context, Request) (*http.Response, error)
	Acquire   func(context.Context) error
	Release   func()
	Projected func(context.Context, PreparedRequest, provider.EventWriter) (provider.Result, error)
}

type responseWriter interface {
	WriteNativeResponse(response *http.Response) error
}

// Execute sends a prepared request using the selected response format.
//
// Native clients receive the response body directly. Other clients consume
// normalized events from the translated request.
//
// Example native response
//
//	{"type":"message","role":"assistant","content":[]}
func (e RequestExecutor) Execute(
	ctx context.Context,
	prepared PreparedRequest,
	writer provider.EventWriter,
) (provider.Result, error) {
	var result provider.Result
	if err := e.Acquire(ctx); err != nil {
		return result, &ExecuteError{
			Status:  http.StatusTooManyRequests,
			Code:    "rate_limited",
			Message: err.Error(),
			Cause:   err,
		}
	}

	defer e.Release()

	if !prepared.NativeIngress {
		return e.Projected(ctx, prepared, writer)
	}

	native, ok := writer.(responseWriter)
	if !ok {
		return result, &ExecuteError{
			Status:  http.StatusInternalServerError,
			Code:    "internal_error",
			Message: "anthropic native request requires a native response writer",
			Cause:   nil,
		}
	}

	log := anthropicRequestLog.Logger()
	response, err := e.Send(ctx, prepared.Request)
	if err != nil {
		log.WarnContext(
			ctx,
			"adapter.anthropic.native_request_failed",
			"request_id",
			prepared.RequestID,
			"err",
			err,
		)

		return result, fmt.Errorf("execute native anthropic request: %w", err)
	}

	defer func() { _ = response.Body.Close() }()

	if err := native.WriteNativeResponse(response); err != nil {
		log.WarnContext(
			ctx,
			"adapter.anthropic.native_response_failed",
			"request_id",
			prepared.RequestID,
			"err",
			err,
		)

		return result, fmt.Errorf("write native anthropic response: %w", err)
	}

	return result, nil
}
