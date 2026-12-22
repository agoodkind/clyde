package adapter

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/klauspost/compress/zstd"
	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
)

const maxResponsesResponseBodyBytes = 8 * 1024 * 1024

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
	if !nativeResponsesZstdEncoded(request.Header.Get("Content-Encoding")) {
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

func prepareNativeCodexResponsesCompaction(
	raw adaptercodex.RawResponsesRequest,
	decodedBody []byte,
	splitter adaptercodex.CompactionSplitter,
	registry *adaptercodex.RawResponsesCompactionV2Registry,
) (
	adaptercodex.RawResponsesRequest,
	*adaptercodex.RawResponsesCompactionTransformer,
	*adaptercodex.RawResponsesCompactionV2Plan,
	*adaptercodex.RawResponsesCompactionV2Recovery,
) {
	decodedRaw := raw
	decodedRaw.Body = decodedBody
	if adaptercodex.DetectRawResponsesCompactionProtocol(
		decodedRaw.Header,
	) == adaptercodex.RawResponsesCompactionV2 {
		transformed, plan := prepareNativeCodexResponsesCompactionV2(
			raw,
			decodedRaw,
			decodedBody,
			splitter,
		)

		return transformed, nil, plan, nil
	}

	injected, recovery, changed := adaptercodex.InjectRawResponsesCompactionV2Recovery(
		decodedRaw,
		registry,
	)
	if changed {
		forwardBody, ok := encodeNativeResponsesBody(
			injected.Body,
			raw.Header.Get("Content-Encoding"),
		)
		if !ok {
			recovery.ReleaseRecovery()
			return raw, nil, nil, nil
		}

		injected.Body = forwardBody

		return injected, nil, nil, recovery
	}

	transformed, transformer := adaptercodex.PrepareRawResponsesCompaction(decodedRaw, splitter)
	if transformer == nil {
		return raw, nil, nil, nil
	}

	forwardBody, ok := encodeNativeResponsesBody(
		transformed.Body,
		raw.Header.Get("Content-Encoding"),
	)
	if !ok {
		return raw, nil, nil, nil
	}

	transformed.Body = forwardBody

	return transformed, transformer, nil, nil
}

func prepareNativeCodexResponsesCompactionV2(
	raw adaptercodex.RawResponsesRequest,
	decodedRaw adaptercodex.RawResponsesRequest,
	decodedBody []byte,
	splitter adaptercodex.CompactionSplitter,
) (adaptercodex.RawResponsesRequest, *adaptercodex.RawResponsesCompactionV2Plan) {
	plan, ok := adaptercodex.PlanRawResponsesCompactionV2(decodedRaw, splitter)
	if !ok {
		return raw, nil
	}

	if bytes.Equal(plan.Request.Body, decodedBody) {
		plan.Request.Body = raw.Body
		return plan.Request, &plan
	}

	forwardBody, ok := encodeNativeResponsesBody(
		plan.Request.Body,
		raw.Header.Get("Content-Encoding"),
	)
	if !ok {
		return raw, nil
	}

	plan.Request.Body = forwardBody

	return plan.Request, &plan
}

func encodeNativeResponsesBody(body []byte, contentEncoding string) ([]byte, bool) {
	if !nativeResponsesZstdEncoded(contentEncoding) {
		return body, true
	}

	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		return nil, false
	}
	defer encoder.Close()

	return encoder.EncodeAll(body, nil), true
}

func transformNativeCodexCompactionResponse(
	response *http.Response,
	transformer *adaptercodex.RawResponsesCompactionTransformer,
	requestStreams bool,
) *http.Response {
	if response == nil || !nativeResponsesZstdEncoded(response.Header.Get("Content-Encoding")) {
		return transformer.TransformResponse(response)
	}

	contentType := strings.ToLower(response.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/event-stream") ||
		(requestStreams && response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices) {
		return transformStreamingNativeCodexCompactionResponse(response, transformer)
	}

	originalBody := response.Body
	wireBody, err := io.ReadAll(io.LimitReader(originalBody, maxResponsesResponseBodyBytes+1))
	if err != nil {
		response.Body = &nativeResponsesPassthroughBody{
			Reader: io.MultiReader(bytes.NewReader(wireBody), originalBody),
			source: originalBody,
		}

		return response
	}

	if len(wireBody) > maxResponsesResponseBodyBytes {
		response.Body = &nativeResponsesPassthroughBody{
			Reader: io.MultiReader(bytes.NewReader(wireBody), originalBody),
			source: originalBody,
		}

		return response
	}

	_ = originalBody.Close()
	response.Body = io.NopCloser(bytes.NewReader(wireBody))
	decoder, err := zstd.NewReader(
		bytes.NewReader(wireBody),
		zstd.WithDecoderMaxMemory(maxResponsesResponseBodyBytes),
	)
	if err != nil {
		return response
	}

	decodedBody, err := io.ReadAll(io.LimitReader(decoder, maxResponsesResponseBodyBytes+1))
	decoder.Close()
	if err != nil || len(decodedBody) > maxResponsesResponseBodyBytes {
		return response
	}

	decodedResponse := *response
	decodedResponse.Header = response.Header.Clone()
	decodedResponse.Header.Del("Content-Encoding")
	decodedResponse.Header.Del("Content-Length")
	decodedResponse.ContentLength = -1
	decodedResponse.Body = io.NopCloser(bytes.NewReader(decodedBody))
	transformed := transformer.TransformResponse(&decodedResponse)
	transformedBody, err := io.ReadAll(transformed.Body)
	_ = transformed.Body.Close()
	if err != nil || bytes.Equal(transformedBody, decodedBody) {
		return response
	}

	transformed.Body = io.NopCloser(bytes.NewReader(transformedBody))

	return transformed
}

func transformStreamingNativeCodexCompactionResponse(
	response *http.Response,
	transformer *adaptercodex.RawResponsesCompactionTransformer,
) *http.Response {
	if !transformer.RequiresTerminalValidation() {
		return transformStreamingNativeCodexCompactionResponseWithoutTerminalValidation(
			response,
			transformer,
		)
	}

	originalBody := response.Body
	wireBody, err := io.ReadAll(io.LimitReader(originalBody, maxResponsesResponseBodyBytes+1))
	if err != nil || len(wireBody) > maxResponsesResponseBodyBytes {
		response.Body = &nativeResponsesPassthroughBody{
			Reader: io.MultiReader(bytes.NewReader(wireBody), originalBody),
			source: originalBody,
		}

		return response
	}

	_ = originalBody.Close()
	decoder, err := zstd.NewReader(
		bytes.NewReader(wireBody),
		zstd.WithDecoderMaxMemory(maxResponsesResponseBodyBytes),
	)
	if err != nil {
		response.Body = io.NopCloser(bytes.NewReader(wireBody))
		return response
	}

	decodedBody, err := io.ReadAll(io.LimitReader(decoder, maxResponsesResponseBodyBytes+1))
	decoder.Close()
	if err != nil || len(decodedBody) > maxResponsesResponseBodyBytes {
		response.Body = io.NopCloser(bytes.NewReader(wireBody))
		return response
	}

	decodedResponse := *response
	decodedResponse.Header = response.Header.Clone()
	decodedResponse.Header.Del("Content-Encoding")
	decodedResponse.Header.Del("Content-Length")
	decodedResponse.ContentLength = -1
	decodedResponse.Body = io.NopCloser(bytes.NewReader(decodedBody))
	transformed := transformer.TransformResponse(&decodedResponse)
	transformedBody, err := io.ReadAll(transformed.Body)
	_ = transformed.Body.Close()
	if err != nil || bytes.Equal(transformedBody, decodedBody) {
		response.Body = io.NopCloser(bytes.NewReader(wireBody))
		return response
	}

	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		response.Body = io.NopCloser(bytes.NewReader(wireBody))
		return response
	}

	encodedBody := encoder.EncodeAll(transformedBody, nil)
	encoder.Close()
	clone := *response
	clone.Header = response.Header.Clone()
	clone.Header.Del("Content-Length")
	clone.ContentLength = -1
	clone.Body = io.NopCloser(bytes.NewReader(encodedBody))

	return &clone
}

func transformStreamingNativeCodexCompactionResponseWithoutTerminalValidation(
	response *http.Response,
	transformer *adaptercodex.RawResponsesCompactionTransformer,
) *http.Response {
	var consumed bytes.Buffer
	probeSource := &nativeResponsesProbeReader{
		source:   response.Body,
		consumed: &consumed,
		probing:  true,
	}
	buffered := bufio.NewReader(probeSource)
	decoder, err := zstd.NewReader(
		buffered,
		zstd.WithDecoderMaxMemory(maxResponsesResponseBodyBytes),
	)
	if err != nil {
		response.Body = &nativeResponsesPassthroughBody{
			Reader: io.MultiReader(bytes.NewReader(consumed.Bytes()), response.Body),
			source: response.Body,
		}

		return response
	}

	probe := make([]byte, 1)
	count, readErr := decoder.Read(probe)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		decoder.Close()
		response.Body = &nativeResponsesPassthroughBody{
			Reader: io.MultiReader(bytes.NewReader(consumed.Bytes()), response.Body),
			source: response.Body,
		}

		return response
	}

	probeSource.stop()
	decodedResponse := *response
	decodedResponse.Header = response.Header.Clone()
	decodedResponse.Header.Del("Content-Encoding")
	decodedResponse.Header.Del("Content-Length")
	decodedResponse.ContentLength = -1
	decodedResponse.Body = &nativeResponsesZstdBody{
		ReadCloser: io.NopCloser(
			io.MultiReader(bytes.NewReader(probe[:count]), decoder.IOReadCloser()),
		),
		source:  response.Body,
		decoder: decoder,
	}

	return transformer.TransformResponse(&decodedResponse)
}

type nativeResponsesProbeReader struct {
	source   io.Reader
	consumed *bytes.Buffer
	probing  bool
}

func (r *nativeResponsesProbeReader) Read(p []byte) (int, error) {
	count, err := r.source.Read(p)
	if r.probing && count > 0 {
		_, _ = r.consumed.Write(p[:count])
	}

	if err != nil {
		return count, fmt.Errorf("read native Responses probe: %w", err)
	}

	return count, nil
}

func (r *nativeResponsesProbeReader) stop() {
	r.probing = false
}

type nativeResponsesZstdBody struct {
	io.ReadCloser
	source  io.Closer
	decoder *zstd.Decoder
}

func (b *nativeResponsesZstdBody) Close() error {
	decoderErr := b.ReadCloser.Close()
	if b.decoder != nil {
		b.decoder.Close()
	}

	sourceErr := b.source.Close()
	if decoderErr != nil {
		slog.Warn(
			"adapter.openai.responses_zstd_close_failed",
			"concern",
			"adapter.chat.dispatch",
			"err",
			decoderErr,
		)

		return fmt.Errorf("close zstd decoder: %w", decoderErr)
	}

	if sourceErr != nil {
		slog.Warn(
			"adapter.openai.responses_zstd_close_failed",
			"concern",
			"adapter.chat.dispatch",
			"err",
			sourceErr,
		)

		return fmt.Errorf("close encoded response body: %w", sourceErr)
	}

	return nil
}

type nativeResponsesPassthroughBody struct {
	io.Reader
	source io.Closer
}

func (b *nativeResponsesPassthroughBody) Close() error {
	if err := b.source.Close(); err != nil {
		slog.Warn(
			"adapter.openai.responses_zstd_close_failed",
			"concern",
			"adapter.chat.dispatch",
			"err",
			err,
		)

		return fmt.Errorf("close passthrough response body: %w", err)
	}

	return nil
}

func nativeResponsesZstdEncoded(contentEncoding string) bool {
	encoding := strings.ToLower(strings.TrimSpace(contentEncoding))
	return encoding == "zstd" || encoding == "zstandard"
}
