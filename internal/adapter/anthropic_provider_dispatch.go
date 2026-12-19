package adapter

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"goodkind.io/clyde/internal/adapter/anthropic"
	anthropicbackend "goodkind.io/clyde/internal/adapter/anthropic/backend"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterrender "goodkind.io/clyde/internal/adapter/render"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	adapterruntime "goodkind.io/clyde/internal/adapter/runtime"
	"goodkind.io/clyde/internal/clock"
)

func (s *Server) dispatchAnthropicProvider(
	w http.ResponseWriter,
	r *http.Request,
	effort string,
	reqID string,
	resolvedReq adapterresolver.ResolvedRequest,
) {
	ctx := anthropic.WithRequestID(r.Context(), reqID)
	var err error
	if resolvedReq.OpenAI.Stream {
		err = s.dispatchAnthropicProviderStream(ctx, w, reqID, resolvedReq)
	} else {
		err = s.dispatchAnthropicProviderCollect(ctx, w, effort, reqID, resolvedReq)
	}

	if err != nil {
		s.respondAdapterError(w, r, err)
	}
}

func (s *Server) dispatchAnthropicProviderCollect(
	ctx context.Context,
	w http.ResponseWriter,
	_ string,
	reqID string,
	resolvedReq adapterresolver.ResolvedRequest,
) error {
	collector := newProviderCollectorWriter()
	ctx, lifecycle := s.beginProviderRequestLifecycle(
		ctx,
		&resolvedReq,
		"oauth",
		reqID,
		resolvedReq.Model,
		false,
	)
	result, runErr := s.anthropicProvider.Execute(ctx, resolvedReq, collector)
	lifecycle.terminal(ctx, result, runErr)
	if runErr != nil {
		return anthropicProviderAdapterError(runErr)
	}

	if result.FinalResponse == nil {
		return adapterErrUpstreamFailed(
			"anthropic",
			"anthropic provider collect path produced no final response",
			nil,
		)
	}

	finishReason := normalizedProviderFinishReason(result)
	var notices []adapterruntime.UsageNotice
	if finishReason == defaultProviderFinishReason {
		notices = s.evaluateUsageNotices(ctx, result.UsageNoticeWindows)
	}

	result.UsageNotices = notices
	finalResponse := *result.FinalResponse
	if currentReply(ctx) != nil {
		if err := s.saveCollectedReply(
			ctx,
			"anthropic",
			&finalResponse,
			collector.events,
			notices,
			s.streamReasoningRenderMode(ctx, resolvedReq.SyntheticThinkingStyle),
		); err != nil {
			return adapterErrInternal("could not save Cursor reply", err)
		}
	} else if len(notices) != 0 {
		finalResponse, _ = adapterruntime.AppendUsageNoticesToResponse(ctx, finalResponse, notices)
	}

	respBody, err := adapteropenai.MarshalDocumentedChatResponse(finalResponse)
	if err != nil {
		s.log.WarnContext(
			ctx,
			"adapter.anthropic.collect_marshal_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"err",
			err,
		)

		return fmt.Errorf("marshal anthropic collect response: %w", err)
	}

	writeJSON(w, respBody)

	return nil
}

func (s *Server) dispatchAnthropicProviderStream(
	ctx context.Context,
	w http.ResponseWriter,
	reqID string,
	resolvedReq adapterresolver.ResolvedRequest,
) error {
	alias := anthropicRequestAlias(resolvedReq)
	streamWriter, err := newProviderStreamWriter(
		ctx,
		s,
		w,
		reqID,
		alias,
		"anthropic",
		resolvedReq.SyntheticThinkingStyle,
	)
	if err != nil {
		return adapterErrInternal(err.Error(), err)
	}

	includeUsage := resolvedReq.OpenAI.StreamOptions != nil &&
		resolvedReq.OpenAI.StreamOptions.IncludeUsage
	streamWriter.configureStreamUsage(includeUsage)
	ctx, lifecycle := s.beginProviderRequestLifecycle(
		ctx,
		&resolvedReq,
		"oauth",
		reqID,
		resolvedReq.Model,
		true,
	)
	streamWriter.onStreamOpened = func() { lifecycle.streamOpened(ctx) }
	result, runErr := s.anthropicProvider.Execute(ctx, resolvedReq, streamWriter)
	lifecycle.terminal(ctx, result, runErr)
	// Anthropic streams sometimes end with a non-nil runErr after the
	// answer text has fully streamed (a late SSE error frame, a
	// scanner error, or a non-clean upstream close). When that
	// happens the OpenAI finalize sequence is still required so
	// Cursor and other OpenAI-SDK clients receive a finish chunk, a
	// usage chunk, and the [DONE] terminator. Codex's dispatcher
	// always finalizes when content was written; the Anthropic path
	// now mirrors that. The Claude Code reference SSE consumer
	// applies the same fallback by deriving stop_reason and using
	// the cumulative usage when message_stop never arrives.
	if runErr != nil {
		return s.handleAnthropicStreamRunErr(
			ctx,
			streamWriter,
			alias,
			reqID,
			runErr,
			result,
			includeUsage,
		)
	}

	finishReason := normalizedProviderFinishReason(result)
	var notices []adapterruntime.UsageNotice
	if finishReason == defaultProviderFinishReason {
		notices = s.evaluateUsageNotices(ctx, result.UsageNoticeWindows)
	}

	result.UsageNotices = notices
	s.log.LogAttrs(
		ctx,
		slog.LevelInfo,
		"adapter.chat.anthropic_stream_finalized",
		slog.String("concern", "adapter.providers.anthropic.sse"),
		slog.String("backend", "anthropic"),
		slog.String("request_id", reqID),
		slog.String("model", alias),
		slog.Bool("include_usage", includeUsage),
		slog.String("finish_reason", finishReason),
		slog.Int("usage_total_tokens", result.Usage.TotalTokens),
	)
	if err := streamWriter.finalizeStream(ctx, result, includeUsage); err != nil {
		if streamWriter.reply != nil && streamWriter.headersWritten {
			return streamWriter.writeStreamError(
				ctx,
				adapterErrInternal("could not complete Cursor reply", err),
			)
		}

		return adapterErrUpstreamFailed("anthropic", err.Error(), err)
	}

	return nil
}

// handleAnthropicStreamRunErr decides between the pre-content error
// path and the post-content finalize-with-partial-result path when the
// Anthropic provider's Execute returns a non-nil error from a streaming
// turn. The streamWriter.headersWritten flag is the boundary: when no
// content has reached the wire we surface a Cursor-safe error envelope,
// and when content has streamed we still emit the OpenAI finalize
// sequence with the partial usage and recovered finish_reason.
func (s *Server) handleAnthropicStreamRunErr(
	ctx context.Context,
	streamWriter *providerStreamWriter,
	alias string,
	reqID string,
	runErr error,
	result adapterprovider.Result,
	includeUsage bool,
) error {
	aerr := anthropicProviderAdapterError(runErr)
	if streamWriter.reply != nil && streamWriter.headersWritten {
		return streamWriter.writeStreamError(ctx, aerr)
	}

	if !streamWriter.headersWritten {
		s.log.LogAttrs(
			ctx,
			slog.LevelInfo,
			"adapter.chat.anthropic_stream_pre_content_error",
			slog.String("concern", "adapter.providers.anthropic.sse"),
			slog.String("backend", "anthropic"),
			slog.String("request_id", reqID),
			slog.String("model", alias),
			slog.String("run_err", sanitizeAnthropicRunErr(runErr)),
			slog.Bool("include_usage", includeUsage),
		)

		return aerr
	}

	finishReason := normalizedProviderFinishReason(result)
	var notices []adapterruntime.UsageNotice
	if finishReason == defaultProviderFinishReason {
		notices = s.evaluateUsageNotices(ctx, result.UsageNoticeWindows)
	}

	result.UsageNotices = notices
	s.log.LogAttrs(
		ctx,
		slog.LevelInfo,
		"adapter.chat.anthropic_stream_finalized_after_runerr",
		slog.String("concern", "adapter.providers.anthropic.sse"),
		slog.String("backend", "anthropic"),
		slog.String("request_id", reqID),
		slog.String("model", alias),
		slog.String("run_err", sanitizeAnthropicRunErr(runErr)),
		slog.Bool("include_usage", includeUsage),
		slog.Bool("headers_written", streamWriter.headersWritten),
		slog.String("finish_reason", finishReason),
		slog.Int("usage_total_tokens", result.Usage.TotalTokens),
	)
	if err := streamWriter.finalizeStream(ctx, result, includeUsage); err != nil {
		s.log.LogAttrs(
			ctx,
			slog.LevelWarn,
			"adapter.chat.stream_finalize_after_runerr_failed",
			slog.String("concern", "adapter.chat.render"),
			slog.String("backend", "anthropic"),
			slog.String("request_id", reqID),
			slog.Any("err", err),
		)
	}

	return nil
}

// sanitizeAnthropicRunErr renders a provider error to a short string
// without leaking response bodies, prompts, tokens, or other sensitive
// data. Only the error type and a fixed-width prefix of the message are
// retained so the log line is queryable but bounded.
func sanitizeAnthropicRunErr(err error) string {
	if err == nil {
		return ""
	}

	msg := err.Error()
	const limit = 200
	if len(msg) > limit {
		msg = msg[:limit] + "..."
	}

	return fmt.Sprintf("%T: %s", err, msg)
}

func (s *Server) prepareAnthropicProviderRequest(
	ctx context.Context,
	req adapterresolver.ResolvedRequest,
	reqID string,
) (anthropic.PreparedRequest, error) {
	alias := anthropicRequestAlias(req)
	jsonSpec := ParseResponseFormat(req.OpenAI.ResponseFormat)
	anthReq, err := s.buildAnthropicWire(
		ctx,
		req.OpenAI,
		&req,
		req.ProviderEffort().String(),
		jsonSpec,
		reqID,
	)
	if err != nil {
		return anthropic.PreparedRequest{}, &anthropic.ExecuteError{
			Status:  http.StatusBadRequest,
			Code:    "invalid_request",
			Message: err.Error(),
			Cause:   err,
		}
	}

	jsonCoercion := anthropic.JSONCoercion{Coerce: nil, Validate: nil}
	if jsonSpec.Mode != "" {
		jsonCoercion = anthropic.JSONCoercion{
			Coerce:   CoerceJSON,
			Validate: LooksLikeJSON,
		}
	}

	prepared := req

	return anthropic.PreparedRequest{
		Request:       anthReq,
		Resolved:      &prepared,
		RequestID:     reqID,
		TrackerKey:    requestContextTrackerKey(req.OpenAI, alias),
		JSONCoercion:  jsonCoercion,
		IncludeUsage:  req.OpenAI.StreamOptions != nil && req.OpenAI.StreamOptions.IncludeUsage,
		Stream:        req.OpenAI.Stream,
		NativeIngress: false,
	}, nil
}

// anthropicRequestAlias mirrors the backend's request-facing alias
// derivation so adapter-side dispatch logs the caller alias rather
// than the resolved snapshot alias.
func anthropicRequestAlias(req adapterresolver.ResolvedRequest) string {
	if alias := strings.TrimSpace(req.Cursor.NormalizedModel); alias != "" {
		return alias
	}

	return strings.TrimSpace(req.OpenAI.Model)
}

func (s *Server) executeAnthropicPreparedRequest(
	ctx context.Context,
	prepared anthropic.PreparedRequest,
	writer adapterprovider.EventWriter,
) (adapterprovider.Result, error) {
	if s.anthr == nil {
		result := adapterprovider.Result{
			Usage: emptyAnthropicOpenAIUsage(),

			FinalResponse:              nil,
			FinishReason:               "",
			SystemFingerprint:          "",
			ReasoningSignaled:          false,
			ReasoningVisible:           false,
			ReasoningSummary:           "",
			DerivedCacheCreationTokens: 0,
			UpstreamResponseID:         "",
			ToolCallCount:              0,
			ToolCallNames:              nil,
			HasSubagentToolCall:        false,
			UsageNoticeWindows:         nil,
			UsageNotices:               nil,
		}
		executeErr := &anthropic.ExecuteError{
			Status:  http.StatusInternalServerError,
			Code:    "oauth_unconfigured",
			Message: "adapter built without anthropic client; set adapter.direct_oauth=true and restart",
			Cause:   nil,
		}

		return result, executeErr
	}

	if err := s.acquire(ctx); err != nil {
		return adapterprovider.Result{}, &anthropic.ExecuteError{
			Status:  http.StatusTooManyRequests,
			Code:    "rate_limited",
			Message: fmt.Sprint(err),
			Cause:   err,
		}
	}

	defer s.release()
	if prepared.Stream || prepared.Request.Stream {
		return s.executeAnthropicPreparedStream(ctx, prepared, writer)
	}

	return s.executeAnthropicPreparedCollect(ctx, prepared, writer)
}

func (s *Server) executeAnthropicPreparedCollect(
	ctx context.Context,
	prepared anthropic.PreparedRequest,
	writer adapterprovider.EventWriter,
) (adapterprovider.Result, error) {
	if prepared.NativeIngress {
		nativeWriter, ok := writer.(*nativeAnthropicJSONWriter)
		if !ok || nativeWriter == nil {
			result := adapterprovider.Result{
				Usage: emptyAnthropicOpenAIUsage(),

				FinalResponse:              nil,
				FinishReason:               "",
				SystemFingerprint:          "",
				ReasoningSignaled:          false,
				ReasoningVisible:           false,
				ReasoningSummary:           "",
				DerivedCacheCreationTokens: 0,
				UpstreamResponseID:         "",
				ToolCallCount:              0,
				ToolCallNames:              nil,
				HasSubagentToolCall:        false,
				UsageNoticeWindows:         nil,
				UsageNotices:               nil,
			}
			executeErr := &anthropic.ExecuteError{
				Status:  http.StatusInternalServerError,
				Code:    "internal_error",
				Message: "anthropic native collect path requires a native response writer",
				Cause:   nil,
			}

			return result, executeErr
		}

		return adapterprovider.Result{}, s.executeAnthropicPreparedCollectNative(
			ctx,
			prepared,
			nativeWriter,
		)
	}

	collector, ok := writer.(*providerCollectorWriter)
	if !ok || collector == nil {
		result := adapterprovider.Result{
			Usage: emptyAnthropicOpenAIUsage(),

			FinalResponse:              nil,
			FinishReason:               "",
			SystemFingerprint:          "",
			ReasoningSignaled:          false,
			ReasoningVisible:           false,
			ReasoningSummary:           "",
			DerivedCacheCreationTokens: 0,
			UpstreamResponseID:         "",
			ToolCallCount:              0,
			ToolCallNames:              nil,
			HasSubagentToolCall:        false,
			UsageNoticeWindows:         nil,
			UsageNotices:               nil,
		}
		executeErr := &anthropic.ExecuteError{
			Status:  http.StatusInternalServerError,
			Code:    "internal_error",
			Message: "anthropic collect provider requires a collector event writer",
			Cause:   nil,
		}

		return result, executeErr
	}

	// Register this outbound Anthropic call in the egress registry so
	// the daemon reload deadline can force-close a wedged HTTP
	// connection. The context cancel from registerEgress propagates
	// through http.Do so the body read unblocks when force-close fires.
	egressCtx, _, releaseEgress := registerEgress(
		ctx,
		s.egressRegistry,
		egressSessionKindHTTP,
		EgressMeta{
			Provider:          "anthropic",
			UpstreamURL:       s.anthr.MessagesURL(),
			UpstreamRequestID: "",
			AttemptNo:         0,
			ParentRequestID:   prepared.RequestID,
		},
	)
	defer releaseEgress("anthropic.collect.done")

	runtime := &collectResponseDispatcher{server: s}
	reqWithWindows, usageWindows := anthropicRequestWithUsageWindowCapture(prepared.Request)
	started := clock.Now()
	result, err := anthropicbackend.RunCollectExecution(
		runtime,
		egressCtx,
		reqWithWindows,
		prepared.Resolved,
		prepared.RequestID,
		started,
		prepared.TrackerKey,
		writer.WriteEvent,
		writer.Flush,
		func() []adapterrender.Event { return collector.events },
	)
	if err != nil {
		s.log.WarnContext(
			egressCtx,
			"adapter.anthropic.collect_execution_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"request_id",
			prepared.RequestID,
			"err",
			err,
		)

		return adapterprovider.Result{}, fmt.Errorf("run anthropic collect execution: %w", err)
	}

	resp := anthropicbackend.MergeCollectedEvents(
		prepared.RequestID,
		preparedRequestAlias(prepared),
		systemFingerprint,
		result.Events,
		result.Usage,
		result.FinishReason,
		anthropicbackend.JSONCoercion{
			Coerce:   prepared.JSONCoercion.Coerce,
			Validate: prepared.JSONCoercion.Validate,
		},
		result.AnthropicStopReason,
	)
	providerResult := anthropicProviderResultFromResponse(&resp)
	providerResult.UsageNoticeWindows = usageWindows()

	return providerResult, nil
}

func (s *Server) executeAnthropicPreparedStream(
	ctx context.Context,
	prepared anthropic.PreparedRequest,
	writer adapterprovider.EventWriter,
) (adapterprovider.Result, error) {
	if prepared.NativeIngress {
		nativeWriter, ok := writer.(*nativeAnthropicStreamWriter)
		if !ok || nativeWriter == nil {
			result := adapterprovider.Result{
				Usage: emptyAnthropicOpenAIUsage(),

				FinalResponse:              nil,
				FinishReason:               "",
				SystemFingerprint:          "",
				ReasoningSignaled:          false,
				ReasoningVisible:           false,
				ReasoningSummary:           "",
				DerivedCacheCreationTokens: 0,
				UpstreamResponseID:         "",
				ToolCallCount:              0,
				ToolCallNames:              nil,
				HasSubagentToolCall:        false,
				UsageNoticeWindows:         nil,
				UsageNotices:               nil,
			}
			executeErr := &anthropic.ExecuteError{
				Status:  http.StatusInternalServerError,
				Code:    "internal_error",
				Message: "anthropic native stream path requires a native response writer",
				Cause:   nil,
			}

			return result, executeErr
		}

		return s.executeAnthropicPreparedStreamNative(ctx, prepared, nativeWriter)
	}

	// Register this outbound Anthropic SSE call in the egress registry.
	// The context cancel propagates through the SSE scan goroutine so
	// force-close under the reload deadline unblocks a wedged reader.
	egressCtx, _, releaseEgress := registerEgress(
		ctx,
		s.egressRegistry,
		egressSessionKindHTTP,
		EgressMeta{
			Provider:          "anthropic",
			UpstreamURL:       s.anthr.MessagesURL(),
			UpstreamRequestID: "",
			AttemptNo:         0,
			ParentRequestID:   prepared.RequestID,
		},
	)
	defer releaseEgress("anthropic.stream.done")

	runtime := &streamResponseDispatcher{server: s}
	reqWithWindows, usageWindows := anthropicRequestWithUsageWindowCapture(prepared.Request)
	started := clock.Now()
	result, err := anthropicbackend.RunStreamExecution(
		runtime,
		egressCtx,
		reqWithWindows,
		prepared.Resolved,
		prepared.RequestID,
		started,
		prepared.TrackerKey,
		writer.WriteEvent,
	)
	providerResult := adapterprovider.Result{
		Usage:                      result.Usage,
		FinishReason:               result.FinishReason,
		SystemFingerprint:          systemFingerprint,
		ToolCallCount:              result.ToolCallCount,
		ToolCallNames:              result.ToolCallNames,
		HasSubagentToolCall:        result.HasSubagentToolCall,
		UsageNoticeWindows:         usageWindows(),
		FinalResponse:              nil,
		ReasoningSignaled:          false,
		ReasoningVisible:           false,
		ReasoningSummary:           "",
		DerivedCacheCreationTokens: 0,
		UpstreamResponseID:         "",
		UsageNotices:               nil,
	}
	if err != nil {
		s.log.WarnContext(
			egressCtx,
			"adapter.anthropic.stream_execution_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"request_id",
			prepared.RequestID,
			"err",
			err,
		)

		return providerResult, fmt.Errorf("run anthropic stream execution: %w", err)
	}

	return providerResult, nil
}

func (s *Server) executeAnthropicPreparedCollectNative(
	ctx context.Context,
	prepared anthropic.PreparedRequest,
	writer *nativeAnthropicJSONWriter,
) error {
	resp, err := s.anthr.Do(ctx, prepared.Request)
	if err != nil {
		s.log.WarnContext(
			ctx,
			"adapter.anthropic.native_collect_request_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"request_id",
			prepared.RequestID,
			"err",
			err,
		)

		return fmt.Errorf("execute native anthropic collect request: %w", err)
	}

	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		s.log.WarnContext(
			ctx,
			"adapter.anthropic.native_collect_read_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"request_id",
			prepared.RequestID,
			"err",
			readErr,
		)

		return fmt.Errorf("read native anthropic collect response: %w", readErr)
	}

	return writer.capture(resp.Header.Clone(), body)
}

func (s *Server) executeAnthropicPreparedStreamNative(
	ctx context.Context,
	prepared anthropic.PreparedRequest,
	writer *nativeAnthropicStreamWriter,
) (adapterprovider.Result, error) {
	resp, err := s.anthr.Do(ctx, prepared.Request)
	if err != nil {
		s.log.WarnContext(
			ctx,
			"adapter.anthropic.native_stream_request_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"request_id",
			prepared.RequestID,
			"err",
			err,
		)

		return adapterprovider.Result{}, fmt.Errorf(
			"execute native anthropic stream request: %w",
			err,
		)
	}

	defer func() { _ = resp.Body.Close() }()
	if err := writer.relay(resp); err != nil {
		s.log.WarnContext(
			ctx,
			"adapter.anthropic.native_stream_relay_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"request_id",
			prepared.RequestID,
			"err",
			err,
		)

		return adapterprovider.Result{}, fmt.Errorf(
			"relay native anthropic stream response: %w",
			err,
		)
	}

	return adapterprovider.Result{
		Usage: emptyAnthropicOpenAIUsage(),

		FinalResponse:              nil,
		FinishReason:               "",
		SystemFingerprint:          "",
		ReasoningSignaled:          false,
		ReasoningVisible:           false,
		ReasoningSummary:           "",
		DerivedCacheCreationTokens: 0,
		UpstreamResponseID:         "",
		ToolCallCount:              0,
		ToolCallNames:              nil,
		HasSubagentToolCall:        false,
		UsageNoticeWindows:         nil,
		UsageNotices:               nil,
	}, nil
}

// anthropicOverloadedStatus is Anthropic's non-standard HTTP status for
// server-side capacity shedding. The same condition arrives on a 200
// stream as an SSE `event: error` frame with error.type
// "overloaded_error"; both spellings mean the identical retryable state.
const anthropicOverloadedStatus = 529

// anthropicOverloadedClientMessage is the client-visible wording for an
// Anthropic capacity shed on the OpenAI route family. Cursor's backend
// sorts BYOK provider failures into a verbatim passthrough bucket and a
// canned "API key rate limit" bucket that erases error.message; the
// upstream wording ("overloaded_error: Overloaded") lands in the canned
// bucket, so this message avoids those tokens while staying truthful.
// The empirical rule is recorded in docs/cursor.md; the original status
// stays visible to diagnostics through UpstreamStatus.
const anthropicOverloadedClientMessage = "anthropic reports its servers are temporarily busy (upstream capacity shed); retry shortly"

func anthropicProviderAdapterError(err error) *adapterError {
	if aerr := anthropicWireBaselineAdapterError(err); aerr != nil {
		return aerr
	}

	var authErr *anthropic.AuthCredentialError
	if errors.As(err, &authErr) {
		aerr := newAdapterError(adapterErrorUpstreamAuthFailed, authErr.Error())
		aerr.Provider = "anthropic"
		aerr.Cause = err

		return aerr
	}

	var execErr *anthropic.ExecuteError
	if errors.As(err, &execErr) {
		// ExecuteError carries an adapter-internal anthropic provider
		// rejection (invalid_request, oauth_unconfigured, rate_limited).
		// The neutral Code carries the typed reason and the status is
		// preserved; applyFamilyShape coerces it into the OpenAI family
		// safe shape at render time, and the OpenAI renderer derives the
		// wire type from the neutral class. No provider wire type lives
		// on the generic struct.
		aerr := adapterErrUpstreamFailed("anthropic", execErr.Message, execErr)
		aerr.HTTPStatus = execErr.Status
		aerr.UpstreamStatus = execErr.Status
		if execErr.Code != "" {
			aerr.Code = execErr.Code
			aerr.Class = classForMappedCode(execErr.Code)
		}

		return aerr
	}

	if upstreamErr, ok := anthropic.AsUpstreamError(err); ok {
		message := upstreamErr.Message
		if message == "" {
			message = upstreamErr.Error()
		}

		// Generalize the previous inline 429 workaround through the
		// shared mapping helper. Every non-2xx upstream from the
		// Anthropic provider flows through mapUpstreamForFamily so
		// Cursor BYOK gets a parseable invalid_request envelope with
		// the upstream message preserved verbatim.
		//
		// ErrorType takes precedence over Status because an Anthropic
		// 200 stream can carry a typed rejection in its first SSE
		// `event: error` frame (CLYDE-439); the wire HTTP status is
		// 200 in that case, so a status-only switch would misroute
		// the failure as upstream_failed. When ErrorType is empty
		// the call failed at the HTTP layer and Status carries the
		// signal.
		codeClass := upstreamClassUnknown
		switch {
		case upstreamErr.ErrorType == anthropic.ErrorKindRateLimit:
			codeClass = upstreamClassRateLimit
		case upstreamErr.ErrorType == anthropic.ErrorKindOverloaded:
			codeClass = upstreamClassServerError
		case upstreamErr.ErrorType == anthropic.ErrorKindAuth:
			codeClass = upstreamClassAuth
		case upstreamErr.ErrorType == anthropic.ErrorKindInvalidRequest:
			codeClass = upstreamClassInvalidRequest
		case upstreamErr.ErrorType == anthropic.ErrorKindAPI:
			codeClass = upstreamClassServerError
		case upstreamErr.Status == http.StatusTooManyRequests:
			codeClass = upstreamClassRateLimit
		case upstreamErr.Status == http.StatusUnauthorized || upstreamErr.Status == http.StatusForbidden:
			codeClass = upstreamClassAuth
		case upstreamErr.Class() == anthropic.ResponseClassRetryableError:
			codeClass = upstreamClassServerError
		case upstreamErr.Status >= 500:
			codeClass = upstreamClassServerError
		case upstreamErr.Status >= 400:
			codeClass = upstreamClassInvalidRequest
		}

		if upstreamErr.ErrorType == anthropic.ErrorKindOverloaded ||
			upstreamErr.Status == anthropicOverloadedStatus {
			message = anthropicOverloadedClientMessage
		}

		aerr := mapUpstreamForFamily(
			adapterRouteOpenAI,
			"anthropic",
			upstreamErr.Status,
			codeClass,
			"",
			message,
		)
		aerr.Cause = err
		aerr.UpstreamStatus = upstreamErr.Status
		original := upstreamErr.OriginalMessage
		if original == "" {
			original = upstreamErr.Message
		}

		aerr.preserveUpstream([]byte(original), upstreamErr.RetryAfter)

		return aerr
	}

	return adapterErrUpstreamFailed("anthropic", err.Error(), err)
}

func anthropicWireBaselineAdapterError(err error) *adapterError {
	if errors.Is(err, anthropic.ErrFlavorUnseeded) {
		return adapterErrBaselineMissing("anthropic", err.Error(), err)
	}

	if errors.Is(err, anthropic.ErrBaselineMissing) ||
		errors.Is(err, anthropic.ErrBaselineInvalid) {
		// The daemon-owned MITM wire baseline is absent or unparseable, so
		// the adapter cannot mirror the claude-cli identity on outbound
		// /v1/messages. Return an operator-actionable HTTP 503 rather than
		// sending a request with no identity headers.
		return adapterErrBaselineMissing(
			"anthropic",
			"anthropic wire baseline is unavailable: seed it by running claude-cli once through the Clyde MITM proxy, or restore the baseline-reference.toml baseline file, then retry",
			err,
		)
	}

	return nil
}

// preparedRequestAlias returns the caller-facing alias for a prepared
// Anthropic request. Native ingress and OpenAI ingress both populate
// Resolved; an empty Resolved falls back to the empty string.
func preparedRequestAlias(prepared anthropic.PreparedRequest) string {
	if prepared.Resolved == nil {
		return ""
	}

	return anthropicRequestAlias(*prepared.Resolved)
}

func anthropicProviderResultFromResponse(resp *adapteropenai.ChatResponse) adapterprovider.Result {
	if resp == nil {
		return adapterprovider.Result{
			Usage: emptyAnthropicOpenAIUsage(),

			FinalResponse:              nil,
			FinishReason:               "",
			SystemFingerprint:          "",
			ReasoningSignaled:          false,
			ReasoningVisible:           false,
			ReasoningSummary:           "",
			DerivedCacheCreationTokens: 0,
			UpstreamResponseID:         "",
			ToolCallCount:              0,
			ToolCallNames:              nil,
			HasSubagentToolCall:        false,
			UsageNoticeWindows:         nil,
			UsageNotices:               nil,
		}
	}

	result := adapterprovider.Result{
		FinalResponse:     resp,
		SystemFingerprint: resp.SystemFingerprint,
		Usage:             emptyAnthropicOpenAIUsage(),

		FinishReason:               "",
		ReasoningSignaled:          false,
		ReasoningVisible:           false,
		ReasoningSummary:           "",
		DerivedCacheCreationTokens: 0,
		UpstreamResponseID:         "",
		ToolCallCount:              0,
		ToolCallNames:              nil,
		HasSubagentToolCall:        false,
		UsageNoticeWindows:         nil,
		UsageNotices:               nil,
	}
	if resp.Usage != nil {
		result.Usage = *resp.Usage
	}

	if len(resp.Choices) > 0 {
		result.FinishReason = resp.Choices[0].FinishReason
		if reasoning := resp.Choices[0].Message.Reasoning; reasoning != "" {
			result.ReasoningSignaled = true
			result.ReasoningVisible = true
			result.ReasoningSummary = reasoning
		}
	}

	return result
}

func emptyAnthropicOpenAIUsage() adapteropenai.Usage {
	return adapteropenai.Usage{
		PromptTokens:            0,
		CompletionTokens:        0,
		TotalTokens:             0,
		PromptTokensDetails:     nil,
		CompletionTokensDetails: nil,
		InputTokens:             0,
		OutputTokens:            0,
		CacheReadTokens:         0,
		CacheWriteTokens:        0,
		MaxTokens:               0,
	}
}

func anthropicRequestWithUsageWindowCapture(
	req anthropic.Request,
) (anthropic.Request, func() []adapterruntime.UsageWindowNoticeInput) {
	var mu sync.Mutex
	var captured []adapterruntime.UsageWindowNoticeInput
	previousOnHeaders := req.OnHeaders
	req.OnHeaders = func(h http.Header) {
		if previousOnHeaders != nil {
			previousOnHeaders(h)
		}

		windows := anthropic.EarlyWarningUsageWindows(h)
		mu.Lock()
		captured = append(captured[:0], windows...)
		mu.Unlock()
	}

	return req, func() []adapterruntime.UsageWindowNoticeInput {
		mu.Lock()
		defer mu.Unlock()
		if len(captured) == 0 {
			return nil
		}

		out := make([]adapterruntime.UsageWindowNoticeInput, len(captured))
		copy(out, captured)

		return out
	}
}

type collectResponseDispatcher struct {
	server *Server
}

func (d *collectResponseDispatcher) Log() *slog.Logger {
	return d.server.log
}

func (d *collectResponseDispatcher) AnthropicStreamClient() anthropicbackend.StreamClient {
	return d.server.anthr
}

func (d *collectResponseDispatcher) TrackAnthropicContextUsage(
	key string,
	raw adapteropenai.Usage,
) anthropicbackend.TrackedUsage {
	tracked := d.server.ctxUsage.Track(key, raw)

	return anthropicbackend.TrackedUsage{
		Usage:      tracked.usage,
		RawPrompt:  tracked.rawPrompt,
		RawTotal:   tracked.rawTotal,
		RolledFrom: tracked.rolledFrom,
	}
}

func (d *collectResponseDispatcher) LogTerminal(
	ctx context.Context,
	ev adapterruntime.RequestEvent,
) {
	adapterruntime.LogTerminal(d.server.log, ctx, d.server.deps.RequestEvents, ev)
}

func (d *collectResponseDispatcher) CacheTTL() string {
	return d.server.cfg.ClientIdentity.PromptCacheTTL
}

type streamResponseDispatcher struct {
	server *Server
}

func (d *streamResponseDispatcher) Log() *slog.Logger {
	return d.server.log
}

func (d *streamResponseDispatcher) AnthropicStreamClient() anthropicbackend.StreamClient {
	return d.server.anthr
}

func (d *streamResponseDispatcher) TrackAnthropicContextUsage(
	key string,
	raw adapteropenai.Usage,
) anthropicbackend.TrackedUsage {
	tracked := d.server.ctxUsage.Track(key, raw)

	return anthropicbackend.TrackedUsage{
		Usage:      tracked.usage,
		RawPrompt:  tracked.rawPrompt,
		RawTotal:   tracked.rawTotal,
		RolledFrom: tracked.rolledFrom,
	}
}

func (d *streamResponseDispatcher) LogTerminal(
	ctx context.Context,
	ev adapterruntime.RequestEvent,
) {
	adapterruntime.LogTerminal(d.server.log, ctx, d.server.deps.RequestEvents, ev)
}

func (d *streamResponseDispatcher) CacheTTL() string {
	return d.server.cfg.ClientIdentity.PromptCacheTTL
}
