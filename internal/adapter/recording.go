package adapter

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"goodkind.io/clyde/internal/mitm/capture"
)

type streamedCapture struct {
	*os.File

	writer *ingressCaptureWriter
	store  *capture.Store
	raw    bool
}

func (s *Server) beginStreamedCapture(
	ctx context.Context,
	hctx *handlerCtx,
) (*streamedCapture, error) {
	writer := s.beginIngressCapture(hctx)
	if writer == nil {
		return nil, nil
	}

	file, err := os.CreateTemp("", "clyde-responses-*")
	if err != nil {
		return nil, fmt.Errorf("create Responses capture: %w", err)
	}

	// Only this open descriptor can read the private request after unlink.
	if err = os.Remove(file.Name()); err != nil {
		if closeErr := file.Close(); closeErr != nil {
			slog.WarnContext(ctx, "adapter.capture.close_failed", "err", closeErr)
		}

		return nil, fmt.Errorf("unlink Responses capture: %w", err)
	}

	return &streamedCapture{
		File:   file,
		writer: writer,
		store:  s.deps.CaptureStore,
		raw:    s.cfg.DebugRawResponsesCapture,
	}, nil
}

func (stream *streamedCapture) Write(data []byte) (int, error) {
	count, err := stream.File.Write(data)
	if err != nil {
		return count, adapterErrInternal("write Responses capture", err)
	}

	return count, nil
}

func (stream *streamedCapture) finish(
	ctx context.Context,
	hctx *handlerCtx,
	started time.Time,
	handlerErr error,
) {
	defer func() {
		if err := stream.Close(); err != nil {
			slog.WarnContext(ctx, "adapter.capture.close_failed", "err", err)
		}
	}()

	if !stream.store.RecordingEnabled() {
		return
	}

	exchange := stream.writer.exchange(hctx.Correlation, hctx.Request, started, handlerErr)
	exchange.RequestHeaders = hctx.Request.Header
	exchange.ResponseHeaders = stream.writer.Header()
	exchange.ResponseBody = stream.writer.body.Bytes()
	stream.store.RecordStreamedJSON(hctx.Correlation, exchange, stream.File, stream.raw)
}
