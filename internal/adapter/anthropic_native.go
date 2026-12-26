package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterrender "goodkind.io/clyde/internal/adapter/render"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/clydeingress"
	"goodkind.io/gklog/correlation"
	"goodkind.io/gklog/trace"
)

const maxAnthropicMessagesBodyBytes = 8 << 20

type nativeMessages interface {
	PrepareMessages(
		backend adapterprovider.Provider,
		header http.Header,
		body []byte,
		requestID string,
		resolve func(string, string) (adapterresolver.ResolvedRequest, error),
	) (adapterprovider.NativeExecution, error)
	CountTokens(ctx context.Context, input io.Reader) (json.RawMessage, int, error)
	MessageFailure(err error) (int, string, string, bool)
}

func (s *Server) handleAnthropicMessages(ctx context.Context, hctx *handlerCtx) (err error) {
	defer trace.Op(ctx, "adapter.anthropic.messages")(&err)
	w := hctx.Writer
	r := hctx.Request
	if r.Method != http.MethodPost {
		return newAdapterError(adapterErrorMethodNotAllowed, "POST required")
	}

	if providerErr := s.ensureProviderAllowed(ctx, BackendAnthropic); providerErr != nil {
		return providerErr
	}

	backend, lookupErr := s.providerRegistry.Lookup(BackendAnthropic)
	if lookupErr != nil {
		return nativeMessagesUnavailable("anthropic backend is not enabled in [adapter]")
	}

	corr := hctx.Correlation
	clydeingress.SetHTTPHeaders(corr, w.Header())
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAnthropicMessagesBodyBytes))
	if err != nil {
		return adapterErrInvalidRequest("failed to read body", err)
	}

	resolve := func(model, effort string) (adapterresolver.ResolvedRequest, error) {
		return s.anthropicNativeResolvedRequest(ctx, model, effort)
	}
	prepared, err := s.messages.PrepareMessages(backend, r.Header, body, corr.RequestID, resolve)
	if err != nil {
		if errors.Is(err, adapterprovider.ErrProviderNotRegistered) {
			return nativeMessagesUnavailable("anthropic backend is not enabled in [adapter]")
		}

		return nativeMessagesInputError(err)
	}

	s.logAnthropicNativeIngress(ctx, corr, r.URL.Path, prepared, len(body))

	return s.executeAnthropicNativePrepared(ctx, w, r, corr.RequestID, prepared)
}

func nativeMessagesUnavailable(message string) *adapterError {
	failure := newAdapterError(adapterErrorUpstreamUnavailable, message)
	failure.Provider = BackendAnthropic.String()

	return failure
}

func nativeMessagesInputError(err error) error {
	invalid, ok := errors.AsType[*adapterprovider.MessageInputError](err)
	if !ok {
		return err
	}

	if invalid.InvalidJSON {
		return adapterErrInvalidJSON("invalid JSON: "+err.Error(), err)
	}

	return adapterErrInvalidRequest(err.Error(), err)
}

func (s *Server) executeAnthropicNativePrepared(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	reqID string,
	prepared adapterprovider.NativeExecution,
) error {
	if prepared.Stream {
		streamWriter, streamErr := newNativeAnthropicStreamWriter(w)
		if streamErr != nil {
			return adapterErrInternal(streamErr.Error(), streamErr)
		}

		execCtx, lifecycle := s.beginProviderRequestLifecycle(
			ctx,
			&prepared.Resolved,
			s.dispatchFor(prepared.Resolved.Provider).path,
			reqID,
			prepared.Model,
			true,
		)
		streamWriter.onStreamOpened = func() { lifecycle.streamOpened(execCtx) }
		result, executeErr := s.executeAnthropicWithFailover(
			execCtx,
			prepared.Model,
			reqID,
			streamWriter,
			prepared.Run,
		)
		lifecycle.terminal(execCtx, result, executeErr)
		if executeErr != nil {
			s.writeAnthropicIngressProviderError(w, r, executeErr)
		}

		return nil
	}

	collector := newNativeAnthropicJSONWriter()
	execCtx, lifecycle := s.beginProviderRequestLifecycle(
		ctx,
		&prepared.Resolved,
		s.dispatchFor(prepared.Resolved.Provider).path,
		reqID,
		prepared.Model,
		false,
	)
	result, executeErr := s.executeAnthropicWithFailover(
		execCtx,
		prepared.Model,
		reqID,
		collector,
		prepared.Run,
	)
	lifecycle.terminal(execCtx, result, executeErr)
	if executeErr != nil {
		s.writeAnthropicIngressProviderError(w, r, executeErr)
		return nil
	}

	if collector.empty() {
		aerr := newAdapterError(
			adapterErrorUpstreamUnavailable,
			"anthropic native collect path produced no response",
		)
		aerr.Provider = BackendAnthropic.String()
		s.writeShapedError(w, r, aerr)

		return nil
	}

	collector.writeTo(w)

	return nil
}

func (s *Server) logAnthropicNativeIngress(
	ctx context.Context,
	corr correlation.Context,
	requestPath string,
	req adapterprovider.NativeExecution,
	bodyBytes int,
) {
	attrs := []slog.Attr{
		slog.String("request_id", corr.RequestID),
		slog.String("path", requestPath),
		slog.String("model", req.Model),
		slog.Bool("stream", req.Stream),
		slog.Int("body_bytes", bodyBytes),
	}
	attrs = append(attrs, corr.Attrs()...)
	s.log.LogAttrs(
		ctx,
		slog.LevelInfo,
		"adapter.anthropic.ingress",
		append(
			[]slog.Attr{
				slog.String("concern", "adapter.providers.anthropic.request"),
			},
			attrs...,
		)...,
	)
}

func (s *Server) handleAnthropicCountTokens(ctx context.Context, hctx *handlerCtx) (err error) {
	defer trace.Op(ctx, "adapter.anthropic.count_tokens")(&err)
	w := hctx.Writer
	r := hctx.Request
	if r.Method != http.MethodPost {
		return newAdapterError(adapterErrorMethodNotAllowed, "POST required")
	}

	if providerErr := s.ensureProviderAllowed(ctx, BackendAnthropic); providerErr != nil {
		return providerErr
	}

	result, status, countErr := s.messages.CountTokens(
		ctx,
		http.MaxBytesReader(w, r.Body, maxAnthropicMessagesBodyBytes),
	)
	if countErr != nil {
		if _, invalid := errors.AsType[*adapterprovider.MessageInputError](countErr); invalid {
			return nativeMessagesInputError(countErr)
		}

		if mapped, ok := errors.AsType[*adapterError](countErr); ok {
			return mapped
		}

		if _, _, _, ok := s.messages.MessageFailure(countErr); ok {
			s.writeAnthropicIngressProviderError(w, r, countErr)

			return nil
		}

		if status == 0 {
			return nativeMessagesUnavailable(countErr.Error())
		}

		s.log.WarnContext(
			ctx,
			"adapter.anthropic.count_tokens_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"status",
			status,
			"err",
			countErr,
		)
		codeClass := anthropicCodeClassForStatus(status)
		aerr := mapUpstreamForFamily(
			adapterRouteAnthropic,
			BackendAnthropic.String(),
			status,
			codeClass,
			"",
			"count_tokens upstream failed",
		)
		s.respondAdapterError(w, r, aerr)

		return nil
	}

	clydeingress.SetHTTPHeaders(hctx.Correlation, w.Header())
	writeJSON(w, result)

	return nil
}

func (s *Server) countTokensViaOAuth(
	ctx context.Context,
	model string,
	body []byte,
) (int, int, error) {
	var tokens, status int
	var emptyResult adapterprovider.Result
	count := func(attemptCtx context.Context, _ adapterprovider.EventWriter) (
		adapterprovider.Result,
		error,
	) {
		var err error
		tokens, status, err = s.anthr.CountTokens(attemptCtx, body)
		if err != nil {
			s.log.WarnContext(
				attemptCtx,
				"adapter.anthropic.count_tokens_attempt_failed",
				"status",
				status,
			)

			return emptyResult, fmt.Errorf("count Anthropic tokens: %w", err)
		}

		return emptyResult, nil
	}
	_, err := s.executeAnthropicWithFailover(
		ctx,
		model,
		correlation.FromContext(ctx).RequestID,
		nil,
		count,
	)

	return tokens, status, err
}

// anthropicNativeResolvedRequest resolves a native `/v1/messages` model
// through the same typed resolver and canonical projection used by the
// OpenAI-shaped surfaces. This keeps every catalog field available to the
// native provider path without a second manual projection to maintain.
func (s *Server) anthropicNativeResolvedRequest(
	ctx context.Context,
	requestedModel string,
	requestedEffort string,
) (adapterresolver.ResolvedRequest, error) {
	var request ChatRequest
	request.Model = requestedModel
	request.ReasoningEffort = requestedEffort
	resolved, err := resolveCursorChatRequest(
		adapterresolver.IngressAnthropic,
		request,
		adapterresolver.NewModelRegistryAdapter(s.modelRegistry()),
	)
	if err != nil {
		s.log.WarnContext(
			ctx,
			"adapter.anthropic.native_resolve_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"model",
			requestedModel,
			"err",
			err,
		)

		if invalidRequestErr, ok := errors.AsType[*adapterresolver.InvalidRequestError](err); ok {
			return resolved, adapterErrInvalidRequest(invalidRequestErr.Error(), err)
		}

		return resolved, adapterErrModelNotFound(
			"model " + requestedModel + " does not resolve to a known backend",
		)
	}

	if resolved.Provider != BackendAnthropic {
		return resolved, adapterErrInvalidRequest(
			"model does not resolve to the anthropic backend",
			nil,
		)
	}

	return resolved, nil
}

func (s *Server) writeAnthropicIngressProviderError(
	w http.ResponseWriter,
	r *http.Request,
	err error,
) {
	if mapped, ok := errors.AsType[*adapterError](err); ok {
		s.respondAdapterError(w, r, mapped)

		return
	}

	if aerr := anthropicWireBaselineAdapterError(err); aerr != nil {
		s.respondAdapterError(w, r, aerr)
		return
	}

	if status, code, message, ok := s.messages.MessageFailure(err); ok {
		aerr := mapUpstreamForFamily(
			adapterRouteAnthropic,
			BackendAnthropic.String(),
			status,
			anthropicCodeClassForStatus(status),
			code,
			message,
		)
		aerr.Cause = err
		s.respondAdapterError(w, r, aerr)

		return
	}

	s.respondAdapterError(
		w,
		r,
		adapterErrUpstreamFailed(BackendAnthropic.String(), err.Error(), err),
	)
}

func anthropicCodeClassForStatus(status int) upstreamCodeClass {
	switch {
	case status == http.StatusTooManyRequests:
		return upstreamClassRateLimit
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return upstreamClassAuth
	case status >= 500:
		return upstreamClassServerError
	case status >= 400:
		return upstreamClassInvalidRequest
	default:
		return upstreamClassUnknown
	}
}

type nativeAnthropicJSONWriter struct {
	status int
	header http.Header
	body   []byte
}

func newNativeAnthropicJSONWriter() *nativeAnthropicJSONWriter {
	return &nativeAnthropicJSONWriter{
		status: http.StatusOK,
		header: make(http.Header),
		body:   nil,
	}
}

func (w *nativeAnthropicJSONWriter) WriteEvent(adapterrender.Event) error {
	return nil
}

func (w *nativeAnthropicJSONWriter) Flush() error {
	return nil
}

// WriteNativeResponse reads the response before committing headers.
//
// The adapter can still send a structured error if the read fails.
//
// Example response
//
//	{"id":"msg_example","type":"message"}
func (w *nativeAnthropicJSONWriter) WriteNativeResponse(resp *http.Response) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		slog.Warn(
			"adapter.anthropic.native_collect_read_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"err",
			err,
		)

		return fmt.Errorf("read native response: %w", err)
	}

	return w.capture(resp.Header, body)
}

func (w *nativeAnthropicJSONWriter) resetForRetry() {
	w.status = http.StatusOK
	w.header = make(http.Header)
	w.body = nil
}

func (w *nativeAnthropicJSONWriter) capture(header http.Header, body []byte) error {
	if w == nil {
		return fmt.Errorf("native anthropic writer missing")
	}

	w.status = http.StatusOK
	w.body = append(w.body[:0], body...)

	w.header = make(http.Header, len(header))
	for key, values := range header {
		cloned := append([]string(nil), values...)
		w.header[key] = cloned
	}

	return nil
}

// empty reports whether the collector captured a response body. The
// caller routes the empty case through the boundary (writeShapedError)
// instead of this writer because rendering the error envelope is the
// boundary's responsibility, not the collector's.
func (w *nativeAnthropicJSONWriter) empty() bool {
	return w == nil || len(w.body) == 0
}

func (w *nativeAnthropicJSONWriter) writeTo(dst http.ResponseWriter) {
	if w == nil {
		return
	}

	for key, values := range w.header {
		for _, value := range values {
			dst.Header().Add(key, value)
		}
	}

	if dst.Header().Get("Content-Type") == "" {
		dst.Header().Set("Content-Type", "application/json")
	}

	dst.WriteHeader(w.status)
	_, _ = dst.Write(w.body)
}

type nativeAnthropicStreamWriter struct {
	w              http.ResponseWriter
	flusher        http.Flusher
	committed      bool
	onStreamOpened func()
}

func newNativeAnthropicStreamWriter(w http.ResponseWriter) (*nativeAnthropicStreamWriter, error) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, fmt.Errorf("response writer does not support streaming")
	}

	return &nativeAnthropicStreamWriter{
		w:              w,
		flusher:        flusher,
		committed:      false,
		onStreamOpened: nil,
	}, nil
}

func (w *nativeAnthropicStreamWriter) WriteEvent(adapterrender.Event) error {
	return nil
}

func (w *nativeAnthropicStreamWriter) Flush() error {
	if w != nil && w.flusher != nil {
		w.flusher.Flush()
	}

	return nil
}

// WriteNativeResponse copies an event stream without translating the body.
//
// The first write commits the original response headers.
//
// Example event
//
//	event: message_stop
//	data: {"type":"message_stop"}
func (w *nativeAnthropicStreamWriter) WriteNativeResponse(resp *http.Response) error {
	if w == nil {
		return fmt.Errorf("native anthropic stream writer missing")
	}

	w.commit(resp.Header.Clone())
	buf := make([]byte, 4096)

	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if writeErr := w.write(buf[:n]); writeErr != nil {
				return writeErr
			}
		}

		if err == nil {
			continue
		}

		if errors.Is(err, io.EOF) {
			return nil
		}

		slog.Warn(
			"adapter.anthropic_native.relay_read_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"err",
			err,
		)

		return fmt.Errorf("read native anthropic stream response: %w", err)
	}
}

func (w *nativeAnthropicStreamWriter) streamCommitted() bool {
	return w != nil && w.committed
}

func (w *nativeAnthropicStreamWriter) resetForRetry() {}

func (w *nativeAnthropicStreamWriter) commit(header http.Header) {
	if w == nil || w.committed {
		return
	}

	for key, values := range header {
		for _, value := range values {
			w.w.Header().Add(key, value)
		}
	}

	if w.w.Header().Get("Content-Type") == "" {
		w.w.Header().Set("Content-Type", "text/event-stream")
	}

	w.w.WriteHeader(http.StatusOK)
	w.committed = true
	if w.onStreamOpened != nil {
		w.onStreamOpened()
	}

	if w.flusher != nil {
		w.flusher.Flush()
	}
}

func (w *nativeAnthropicStreamWriter) write(chunk []byte) error {
	if w == nil {
		return fmt.Errorf("native anthropic stream writer missing")
	}

	if !w.committed {
		w.commit(http.Header{"Content-Type": {"text/event-stream"}})
	}

	if _, err := w.w.Write(chunk); err != nil {
		slog.Warn(
			"adapter.anthropic_native.write_chunk_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"err",
			err,
		)

		return fmt.Errorf("write native anthropic stream chunk: %w", err)
	}

	return w.Flush()
}

var (
	_ adapterprovider.EventWriter = (*nativeAnthropicJSONWriter)(nil)
	_ adapterprovider.EventWriter = (*nativeAnthropicStreamWriter)(nil)
	_ retryResettableWriter       = (*nativeAnthropicJSONWriter)(nil)
	_ streamCommitReporter        = (*nativeAnthropicStreamWriter)(nil)
	_ retryResettableWriter       = (*nativeAnthropicStreamWriter)(nil)
)
