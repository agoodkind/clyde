package adapter

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/klauspost/compress/zstd"
	"goodkind.io/clyde/internal/adapter/openai"
)

const maxResponsesResponseBodyBytes = openai.MaxResponseBodyBytes

// responsesUpload preserves compressed bytes for native forwarding.
type responsesUpload struct {
	reader  *bufio.Reader
	wire    *bytes.Buffer
	decoder *zstd.Decoder
	limit   int64
}

func (upload *responsesUpload) Write(data []byte) (int, error) {
	if upload.wire == nil {
		return len(data), nil
	}

	count, err := upload.wire.Write(data)
	if err != nil {
		return count, fmt.Errorf("buffer compressed request: %w", err)
	}

	return count, nil
}

func openResponsesUpload(
	writer http.ResponseWriter,
	request *http.Request,
	limit int64,
) (*responsesUpload, error) {
	if limit > 0 && request.ContentLength > limit {
		return nil, requestBodyTooLarge(limit)
	}

	source := requestBodyReader(writer, request.Body, limit)
	upload := &responsesUpload{reader: nil, wire: nil, decoder: nil, limit: limit}
	if !openai.ResponsesZstdEncoded(request.Header.Get("Content-Encoding")) {
		upload.reader = bufio.NewReader(source)

		return upload, nil
	}

	upload.wire = new(bytes.Buffer)
	options := []zstd.DOption{zstd.WithDecoderConcurrency(1)}
	if limit > 0 {
		window := uint64(max(limit, zstd.MinWindowSize))
		options = append(options, zstd.WithDecoderMaxMemory(window))
	}

	decoder, err := zstd.NewReader(io.TeeReader(source, upload), options...)
	if err != nil {
		return nil, adapterErrInternal("create zstd request decoder", err)
	}

	upload.decoder = decoder
	upload.reader = bufio.NewReader(requestBodyReader(nil, decoder.IOReadCloser(), limit))

	return upload, nil
}

func (upload *responsesUpload) Read(dst []byte) (int, error) {
	count, err := upload.reader.Read(dst)
	if err != nil && !errors.Is(err, io.EOF) {
		return count, upload.readError(err)
	}

	if err != nil {
		return count, io.EOF
	}

	return count, nil
}

func (upload *responsesUpload) readError(err error) error {
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok ||
		(upload.limit > 0 && errors.Is(err, zstd.ErrDecoderSizeExceeded)) {
		return requestBodyTooLarge(upload.limit)
	}

	if upload.decoder != nil {
		return adapterErrInvalidRequest("invalid zstd request body", err)
	}

	return adapterErrInvalidRequest("failed to read body", err)
}

func (upload *responsesUpload) buffered() ([]byte, []byte, error) {
	body, err := io.ReadAll(upload.reader)
	if err != nil {
		return nil, nil, upload.readError(err)
	}

	if upload.wire != nil {
		return upload.wire.Bytes(), body, nil
	}

	return body, body, nil
}
