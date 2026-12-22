package antigravity

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

const streamIdleTimeout = 120 * time.Second

var errStreamIdle = fmt.Errorf("stream idle for 120 seconds: %w", context.DeadlineExceeded)

// Bound the wait for headers and each subsequent gap in response bytes.
// Project lookup and model discovery still use the original client timeout.
func (client *Client) sendStream(request *http.Request) (*http.Response, error) {
	streaming := *client.httpClient
	streaming.Timeout = 0

	ctx, cancel := context.WithCancelCause(request.Context())
	timer := time.AfterFunc(streamIdleTimeout, func() { cancel(errStreamIdle) })
	response, err := streaming.Do(request.WithContext(ctx))
	if err != nil {
		timer.Stop()
		cancel(nil)
		slog.WarnContext(ctx, "adapter.antigravity.request_send_failed")

		return nil, fmt.Errorf("send Code Assist request: %w", err)
	}

	timer.Reset(streamIdleTimeout)
	response.Body = &streamBody{
		ReadCloser: response.Body,
		timer:      timer,
		done:       ctx.Done(),
		cancel:     cancel,
	}

	return response, nil
}

type streamBody struct {
	io.ReadCloser

	timer  *time.Timer
	done   <-chan struct{}
	cancel context.CancelCauseFunc
}

func (body *streamBody) Read(buffer []byte) (int, error) {
	count, err := body.ReadCloser.Read(buffer)
	if err != nil {
		body.timer.Stop()
		if errors.Is(err, io.EOF) {
			return count, io.EOF
		}

		return count, fmt.Errorf("read Code Assist stream: %w", err)
	}

	if count > 0 {
		body.timer.Reset(streamIdleTimeout)
		// Close can cancel the request while Read returns its last bytes.
		select {
		case <-body.done:
			body.timer.Stop()
		default:
		}
	}

	return count, nil
}

func (body *streamBody) Close() error {
	body.cancel(nil)
	body.timer.Stop()
	if err := body.ReadCloser.Close(); err != nil {
		slog.Warn("adapter.antigravity.stream_close_failed", "err", err)

		return fmt.Errorf("close Code Assist stream: %w", err)
	}

	return nil
}
