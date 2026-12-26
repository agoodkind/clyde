package openai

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
)

// MaxResponseBodyBytes limits buffering for response transforms and storage.
const MaxResponseBodyBytes = 8 * 1024 * 1024

// ResponseTransformer edits a decoded HTTP response.
type ResponseTransformer interface {
	TransformResponse(response *http.Response) *http.Response
	RequiresTerminalValidation() bool
}

// EncodeResponsesBody applies the original request compression.
//
// The caller can reuse the input bytes for uncompressed requests.
//
// Results:
//   - encoded: bytes to send to the provider.
//   - ok: whether compression succeeded.
func EncodeResponsesBody(body []byte, contentEncoding string) ([]byte, bool) {
	if !ResponsesZstdEncoded(contentEncoding) {
		return body, true
	}

	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		return nil, false
	}
	defer encoder.Close()

	return encoder.EncodeAll(body, nil), true
}

// TransformResponse applies a provider transform to a decoded response.
//
// For streaming replies the transform selects incremental or terminal
// validation. On decode failure the original bytes remain available.
//
// Results:
// Example result:
//
//	Content-Encoding: zstd
func TransformResponse(
	response *http.Response,
	transformer ResponseTransformer,
	streaming bool,
) *http.Response {
	if response == nil || !ResponsesZstdEncoded(response.Header.Get("Content-Encoding")) {
		return transformer.TransformResponse(response)
	}

	if streaming && !transformer.RequiresTerminalValidation() {
		return transformIncrementalResponse(response, transformer)
	}

	originalBody := response.Body
	wireBody, err := io.ReadAll(io.LimitReader(originalBody, MaxResponseBodyBytes+1))
	if err != nil || len(wireBody) > MaxResponseBodyBytes {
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
		zstd.WithDecoderMaxMemory(MaxResponseBodyBytes),
	)
	if err != nil {
		return response
	}

	decodedBody, err := io.ReadAll(io.LimitReader(decoder, MaxResponseBodyBytes+1))
	decoder.Close()
	if err != nil || len(decodedBody) > MaxResponseBodyBytes {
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

	if !streaming {
		transformed.Body = io.NopCloser(bytes.NewReader(transformedBody))

		return transformed
	}

	encodedBody, ok := EncodeResponsesBody(transformedBody, response.Header.Get("Content-Encoding"))
	if !ok {
		return response
	}

	clone := *response
	clone.Header = response.Header.Clone()
	clone.Header.Del("Content-Length")
	clone.ContentLength = -1
	clone.Body = io.NopCloser(bytes.NewReader(encodedBody))

	return &clone
}

func transformIncrementalResponse(
	response *http.Response,
	transformer ResponseTransformer,
) *http.Response {
	var consumed bytes.Buffer
	probeSource := &nativeResponsesProbeReader{
		source:   response.Body,
		consumed: &consumed,
		probing:  true,
	}
	buffered := bufio.NewReader(probeSource)
	decoder, err := zstd.NewReader(buffered, zstd.WithDecoderMaxMemory(MaxResponseBodyBytes))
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

// ResponsesZstdEncoded checks the content encoding of a Responses message.
//
// Both accepted spellings select the same decoder.
//
// Example inputs:
//
//	"zstd", "zstandard"
func ResponsesZstdEncoded(contentEncoding string) bool {
	encoding := strings.ToLower(strings.TrimSpace(contentEncoding))

	return encoding == "zstd" || encoding == "zstandard"
}
