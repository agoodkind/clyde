package adapter

import (
	"context"
	"log/slog"
	"time"

	"goodkind.io/clyde/internal/mitm/capture"
)

type streamedCapture struct {
	uploadCopy

	writer *ingressCaptureWriter
	store  *capture.Store
	raw    bool
}

// beginStreamedCapture returns nil when ingress capture is off.
func (s *Server) beginStreamedCapture(hctx *handlerCtx) *streamedCapture {
	writer := s.beginIngressCapture(hctx)
	if writer == nil {
		return nil
	}

	return &streamedCapture{
		uploadCopy: newUploadCopy(uploadMemoryBytes),
		writer:     writer,
		store:      s.deps.CaptureStore,
		raw:        s.cfg.DebugRawResponsesCapture,
	}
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

	upload, err := stream.content()
	if err != nil {
		slog.WarnContext(ctx, "adapter.capture.rewind_failed", "err", err)

		return
	}

	exchange := stream.writer.exchange(hctx.Correlation, hctx.Request, started, handlerErr)
	exchange.RequestHeaders = hctx.Request.Header
	exchange.ResponseHeaders = stream.writer.Header()
	exchange.ResponseBody = stream.writer.body.Bytes()
	stream.store.RecordStreamedJSON(hctx.Correlation, exchange, upload, stream.raw)
}
