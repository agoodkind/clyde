package adapter

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/adapter/responsestore"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/mitm/capture"
)

const nativeResponseSaveTimeout = 5 * time.Second

var (
	errNativeResponseStorageLimit = errors.New("native response exceeded the storage limit")
	errNativeResponseEncoding     = errors.New(
		"native response uses an unsupported content encoding",
	)
)

type nativeResponseStorage struct {
	record   responsestore.Record
	wire     *capture.CappedBuffer
	encoding nativeResponseEncoding
	stream   bool
	saved    bool
}

type nativeResponseEncoding string

const (
	nativeEncodingIdentity nativeResponseEncoding = "identity"
	nativeEncodingGzip     nativeResponseEncoding = "gzip"
	nativeEncodingBrotli   nativeResponseEncoding = "br"
	nativeEncodingZstd     nativeResponseEncoding = "zstd"
)

func (s *Server) observeNativeResponse(
	writer http.ResponseWriter,
	response *http.Response,
	resolved resolver.ResolvedRequest,
	stream bool,
	succeeded bool,
) *nativeResponseStorage {
	if !succeeded || !s.savesResponses(resolved.Responses) {
		return nil
	}

	responseID := newSavedResponseID()
	storage := &nativeResponseStorage{
		record: responseStorageRecord(responseID, resolved, resolved.Responses.Input),
		wire:   nil,
		encoding: nativeResponseEncoding(
			strings.ToLower(strings.TrimSpace(response.Header.Get("Content-Encoding"))),
		),
		stream: stream,
		saved:  false,
	}
	if !stream || (storage.encoding != "" && storage.encoding != nativeEncodingIdentity) {
		storage.wire = capture.NewCappedBuffer(maxResponsesResponseBodyBytes)
	}

	writer.Header().Set(storedResponseHeader, responseID)

	return storage
}

func (s *Server) persistNativeResponse(ctx context.Context, storage *nativeResponseStorage) {
	if storage.saved || len(storage.record.Output) == 0 {
		return
	}

	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nativeResponseSaveTimeout)
	defer cancel()

	if err := s.deps.Responses.Save(saveCtx, storage.record, clock.Now()); err != nil {
		s.log.WarnContext(
			ctx,
			"adapter.responses.native_save_failed",
			"error_type",
			fmt.Sprintf("%T", err),
		)

		return
	}

	storage.saved = true
}

func (storage *nativeResponseStorage) readBuffered(ctx context.Context, cleanEOF bool) error {
	if storage.wire == nil {
		return nil
	}

	if storage.wire.Truncated() {
		return nativeResponseObservationError(ctx, "buffer wire", errNativeResponseStorageLimit)
	}

	reader, err := openNativeResponseStorageBody(ctx, storage.wire.Bytes(), storage.encoding)
	if err != nil {
		return err
	}
	defer reader.Close()

	data, err := io.ReadAll(io.LimitReader(reader, maxResponsesResponseBodyBytes+1))
	if err != nil {
		return nativeResponseObservationError(ctx, "read decoded response", err)
	}

	if len(data) > maxResponsesResponseBodyBytes {
		return nativeResponseObservationError(ctx, "buffer decoded", errNativeResponseStorageLimit)
	}

	if !storage.stream {
		storage.readCompletedResponse(data, false)

		return nil
	}

	parser := newPassthroughSSEUsageParser()
	parser.completedResponse = storage.readTerminalEvent
	parser.Write(data)

	if cleanEOF {
		parser.Usage()
	}

	return nil
}

func (storage *nativeResponseStorage) readTerminalEvent(data []byte) {
	var event struct {
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(data, &event) == nil {
		storage.readCompletedResponse(event.Response, true)
	}
}

func (storage *nativeResponseStorage) readCompletedResponse(data []byte, stream bool) {
	var response struct {
		ID     string                 `json:"id"`
		Status openai.ResponsesStatus `json:"status"`
	}
	if json.Unmarshal(data, &response) != nil || response.ID == "" {
		return
	}

	if response.Status != openai.ResponsesStatusCompleted && (!stream || response.Status != "") {
		return
	}

	storage.record.UpstreamID = response.ID
	storage.record.Output = bytes.Clone(data)
}

func openNativeResponseStorageBody(
	ctx context.Context,
	data []byte,
	encoding nativeResponseEncoding,
) (io.ReadCloser, error) {
	reader := bytes.NewReader(data)
	switch encoding {
	case "", nativeEncodingIdentity:
		return io.NopCloser(reader), nil
	case nativeEncodingGzip:
		decoded, err := gzip.NewReader(reader)
		if err != nil {
			return nil, nativeResponseObservationError(ctx, "open gzip response", err)
		}

		return decoded, nil
	case nativeEncodingBrotli:
		return io.NopCloser(brotli.NewReader(reader)), nil
	case nativeEncodingZstd:
		decoded, err := zstd.NewReader(
			reader,
			zstd.WithDecoderMaxMemory(maxResponsesResponseBodyBytes),
		)
		if err != nil {
			return nil, nativeResponseObservationError(ctx, "open zstd response", err)
		}

		return decoded.IOReadCloser(), nil
	default:
		return nil, nativeResponseObservationError(ctx, "select decoder", errNativeResponseEncoding)
	}
}

func nativeResponseObservationError(ctx context.Context, operation string, err error) error {
	slog.WarnContext(
		ctx,
		"adapter.responses.native_observation_failed",
		"operation",
		operation,
		"error_type",
		fmt.Sprintf("%T", err),
	)

	return fmt.Errorf("observe native response: %s: %w", operation, err)
}
