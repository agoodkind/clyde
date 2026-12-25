package adapter

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	"goodkind.io/clyde/internal/adapter/ingresscontract"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterrender "goodkind.io/clyde/internal/adapter/render"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	adapterruntime "goodkind.io/clyde/internal/adapter/runtime"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/clydeingress"
	"goodkind.io/clyde/internal/livetrack"
	"goodkind.io/gklog/correlation"
)

func nativePatchRepresentationForResolvedCursorRoute(
	resolved adapterresolver.ResolvedRequest,
) adapterrender.NativePatchRepresentation {
	if strings.HasPrefix(strings.TrimSpace(resolved.Cursor.NormalizedModel), "clyde-codex-") {
		return adapterrender.NativePatchRepresentationJSON
	}

	return adapterrender.NativePatchRepresentationRaw
}

// codexEgressContext builds a derived context for a Codex provider
// Execute call. It:
//
//  1. Registers a parent egress session so the reload drain tracks
//     the overall websocket transport lifetime.
//  2. Injects a BeforeAttempt hook via codex.WithBeforeAttempt so
//     each retry attempt is registered as a nested child session.
//
// The caller must invoke the returned release func when Execute returns.
func (s *Server) codexEgressContext(
	ctx context.Context,
	requestID string,
	wsURL string,
) (context.Context, func(string)) {
	egressCtx, parentSess, releaseEgress := registerEgress(
		ctx,
		s.egressRegistry,
		egressSessionKindWebsocket,
		EgressMeta{
			Provider:          adapterresolver.ProviderCodex.String(),
			UpstreamURL:       wsURL,
			UpstreamRequestID: "",
			AttemptNo:         0,
			ParentRequestID:   requestID,
		},
	)
	// BeforeAttempt hook: called by the transport's retry loop for each
	// attempt (1-based). Registers the attempt as a nested child of the
	// parent egress session so operators can correlate attempt spans.
	hook := func(attemptCtx context.Context, attemptNo int) (context.Context, func(string)) {
		childCtx, _, releaseAttempt := registerEgress(
			attemptCtx,
			s.egressRegistry,
			egressSessionKindAttempt,
			EgressMeta{
				Provider:          adapterresolver.ProviderCodex.String(),
				UpstreamURL:       wsURL,
				UpstreamRequestID: "",
				AttemptNo:         attemptNo,
				ParentRequestID:   requestID,
			},
			livetrack.WithParent(parentSess),
		)

		return childCtx, releaseAttempt
	}
	egressCtx = adaptercodex.WithBeforeAttempt(egressCtx, hook)

	return egressCtx, releaseEgress
}

func (s *Server) codexRawResponsesEgressContext(
	ctx context.Context,
	requestID string,
) (context.Context, func(string)) {
	upstreamURL := adaptercodex.ResponsesBaseURL(s.cfg.Codex.BaseURL)
	egressCtx, parentSession, releaseEgress := registerEgress(
		ctx,
		s.egressRegistry,
		egressSessionKindHTTP,
		EgressMeta{
			Provider:          adapterresolver.ProviderCodex.String(),
			UpstreamURL:       upstreamURL,
			UpstreamRequestID: "",
			AttemptNo:         0,
			ParentRequestID:   requestID,
		},
	)
	hook := func(attemptCtx context.Context, attemptNumber int) (context.Context, func(string)) {
		childCtx, _, releaseAttempt := registerEgress(
			attemptCtx,
			s.egressRegistry,
			egressSessionKindAttempt,
			EgressMeta{
				Provider:          adapterresolver.ProviderCodex.String(),
				UpstreamURL:       upstreamURL,
				UpstreamRequestID: "",
				AttemptNo:         attemptNumber,
				ParentRequestID:   requestID,
			},
			livetrack.WithParent(parentSession),
		)

		return childCtx, releaseAttempt
	}

	return adaptercodex.WithBeforeAttempt(egressCtx, hook), releaseEgress
}

// codexCompletedAttrs reports usage for streaming and buffered replies.
func codexCompletedAttrs(
	reqID string,
	alias string,
	usage adapteropenai.Usage,
	result adapterprovider.Result,
	finishReason string,
	durationMs int64,
	stream bool,
) []slog.Attr {
	return []slog.Attr{
		slog.String("request_id", reqID),
		slog.String("model", alias),
		slog.Int("prompt_tokens", usage.PromptTokens),
		slog.Int("completion_tokens", usage.CompletionTokens),
		slog.Int("cache_read_tokens", usage.CachedTokens()),
		slog.Int("cache_creation_tokens", usage.WrittenTokens()),
		slog.Bool("cache_creation_reported", usage.CacheWritesReported()),
		slog.Int("derived_cache_creation_tokens", result.DerivedCacheCreationTokens),
		slog.Int64("duration_ms", durationMs),
		slog.Bool("stream", stream),
		slog.String("backend", adapterresolver.ProviderCodex.String()),
		slog.String("provider_path", "provider"),
		slog.String("finish_reason", finishReason),
		slog.Bool("reasoning_signaled", result.ReasoningSignaled),
		slog.Bool("reasoning_visible", result.ReasoningVisible),
		slog.Int("tool_call_count", result.ToolCallCount),
		slog.Any("tool_call_names", result.ToolCallNames),
		slog.Bool("has_subagent_tool_call", result.HasSubagentToolCall),
	}
}

// dispatchCodexProvider routes a Codex-bound request through the new
// codex.Provider via the Server's provider.Registry. It is invoked
// by dispatchResolvedChat when the resolver successfully maps the
// request to ProviderCodex and a Codex provider is registered.
//
// Streaming and non-streaming share the same Provider.Execute call;
// the writer choice is what differs. The streaming writer forwards
// chunks over SSE in real time. The non-streaming writer buffers
// chunks and the merged ChatResponse is written once Execute
// returns.
func (s *Server) dispatchCodexProvider(
	w http.ResponseWriter,
	r *http.Request,
	req ChatRequest,
	reqID string,
	ingressCtx ingresscontract.IngressContext,
	resolvedReq adapterresolver.ResolvedRequest,
) {
	started := clock.Now()
	_ = ingressCtx // resolvedReq.Cursor carries the same value; keep parameter for future hooks.

	alias := resolvedRequestAlias(&resolvedReq)
	ctx := r.Context()
	if adapterruntime.ExecutionIDFromContext(ctx) == "" {
		ctx = adapterruntime.WithExecutionID(ctx, newExecutionID())
	}

	s.emitRequestStarted(ctx, &resolvedReq, "direct", reqID, alias, req.Stream)

	if req.Stream {
		s.dispatchCodexProviderStream(ctx, w, r, req, reqID, started, resolvedReq)
		return
	}

	s.dispatchCodexProviderCollect(ctx, w, r, req, reqID, started, resolvedReq)
}

func (s *Server) dispatchCodexProviderStream(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	req ChatRequest,
	reqID string,
	started time.Time,
	resolvedReq adapterresolver.ResolvedRequest,
) {
	alias := resolvedRequestAlias(&resolvedReq)
	writer, err := newProviderStreamWriterWithOptions(
		ctx,
		s,
		w,
		reqID,
		alias,
		adapterresolver.ProviderCodex.String(),
		adapterrender.EventRendererOptions{
			ReasoningRenderMode: s.streamReasoningRenderMode(
				ctx,
				resolvedReq.SyntheticThinkingStyle,
			),
			NativePatchRepresentation: nativePatchRepresentationForResolvedCursorRoute(resolvedReq),
		},
	)
	if err != nil {
		s.respondAdapterError(w, r, adapterErrInternal(err.Error(), err))
		return
	}

	writer.configureStreamUsage(req.StreamOptions != nil && req.StreamOptions.IncludeUsage)

	s.emitRequestStreamOpened(ctx, &resolvedReq, "direct", reqID, alias)

	// Register the overall Codex egress call and inject the per-attempt
	// hook before dispatching to the provider.
	egressCtx, releaseEgress := s.codexEgressContext(ctx, reqID, adaptercodex.WebsocketURL(""))
	defer releaseEgress("codex.stream.done")

	result, runErr := s.codexProvider.Execute(egressCtx, resolvedReq, writer)
	if runErr != nil {
		s.handleCodexProviderStreamError(ctx, w, r, writer, runErr, resolvedReq, reqID, started)
		return
	}

	corr := clydeingress.WithUpstreamResponseID(
		correlation.FromContext(ctx),
		result.UpstreamResponseID,
	)
	ctx = correlation.WithContext(ctx, corr)
	usage := result.Usage
	finishReason := normalizedProviderFinishReason(result)
	var notices []adapterruntime.UsageNotice
	if finishReason == defaultProviderFinishReason {
		notices = s.evaluateUsageNotices(ctx, result.UsageNoticeWindows)
	}

	result.UsageNotices = notices
	if resolvedReq.ContextBudget.InputTokens > 0 {
		usage.MaxTokens = resolvedReq.ContextBudget.InputTokens
	}

	result.Usage = usage
	if err := writer.finalizeStream(
		ctx,
		result,
		req.StreamOptions != nil && req.StreamOptions.IncludeUsage,
	); err != nil {
		s.log.LogAttrs(
			ctx,
			slog.LevelWarn,
			"adapter.chat.stream_finalize_error",
			slog.String("concern", "adapter.chat.render"),
			slog.String("backend", adapterresolver.ProviderCodex.String()),
			slog.String("request_id", reqID),
			slog.String("alias", alias),
			slog.Any("err", err),
		)
		if writer.reply != nil {
			aerr := adapterErrInternal("could not complete Cursor reply", err)
			if writer.headersWritten {
				_ = writer.writeStreamError(ctx, aerr)
			} else {
				s.respondAdapterError(w, r, aerr)
			}
		}

		return
	}

	s.logCodexProviderCompletion(ctx, resolvedReq, reqID, started, result, true)
}

func (s *Server) handleCodexProviderStreamError(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	writer *providerStreamWriter,
	runErr error,
	resolvedReq adapterresolver.ResolvedRequest,
	reqID string,
	started time.Time,
) {
	alias := resolvedRequestAlias(&resolvedReq)
	aerr := codexProviderAdapterError(runErr)
	aerr.Backend = resolvedReq.Provider.String()
	aerr.ModelAlias = alias
	aerr.ResolvedModelName = resolvedReq.Model
	aerr.Cause = runErr
	s.logCodexProviderError(ctx, reqID, alias, aerr, writer.headersWritten)
	s.logCodexProviderTerminalFailure(ctx, resolvedReq, reqID, started, runErr, true)
	if writer.headersWritten {
		if err := writer.writeStreamError(ctx, aerr); err != nil {
			s.log.LogAttrs(
				ctx,
				slog.LevelWarn,
				"adapter.chat.stream_error_write_failed",
				slog.String("concern", "adapter.chat.render"),
				slog.String("backend", adapterresolver.ProviderCodex.String()),
				slog.String("request_id", reqID),
				slog.Any("err", err),
			)
		}

		return
	}

	s.respondAdapterError(w, r, aerr)
}

func (s *Server) dispatchCodexProviderCollect(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	_ ChatRequest,
	reqID string,
	started time.Time,
	resolvedReq adapterresolver.ResolvedRequest,
) {
	alias := resolvedRequestAlias(&resolvedReq)
	collector := newProviderCollectorWriter()
	// Register the overall Codex egress call and inject the per-attempt
	// hook before dispatching to the provider.
	egressCtx, releaseEgress := s.codexEgressContext(ctx, reqID, adaptercodex.WebsocketURL(""))
	defer releaseEgress("codex.collect.done")

	result, runErr := s.codexProvider.Execute(egressCtx, resolvedReq, collector)
	if runErr != nil {
		aerr := codexProviderAdapterError(runErr)
		aerr.Backend = resolvedReq.Provider.String()
		aerr.ModelAlias = alias
		aerr.ResolvedModelName = resolvedReq.Model
		aerr.Cause = runErr
		s.logCodexProviderError(ctx, reqID, alias, aerr, false)
		s.logCodexProviderTerminalFailure(ctx, resolvedReq, reqID, started, runErr, false)
		s.respondAdapterError(w, r, aerr)

		return
	}

	corr := clydeingress.WithUpstreamResponseID(
		correlation.FromContext(ctx),
		result.UpstreamResponseID,
	)
	ctx = correlation.WithContext(ctx, corr)
	finishReason := normalizedProviderFinishReason(result)
	var notices []adapterruntime.UsageNotice
	if finishReason == defaultProviderFinishReason {
		notices = s.evaluateUsageNotices(ctx, result.UsageNoticeWindows)
	}

	result.UsageNotices = notices
	mergedEvents := collector.events
	if currentReply(ctx) == nil {
		mergedEvents = adapterruntime.EventsWithInjectedUsageNotices(ctx, mergedEvents, notices)
	}

	merged := adaptercodex.MergeEventsWithNativePatchRepresentation(
		reqID,
		alias,
		systemFingerprint,
		mergedEvents,
		codexRunResult(result),
		nativePatchRepresentationForResolvedCursorRoute(resolvedReq),
	)
	if currentReply(ctx) != nil {
		if err := s.saveCollectedReply(
			ctx,
			adapterresolver.ProviderCodex.String(),
			&merged,
			collector.events,
			notices,
			s.streamReasoningRenderMode(ctx, resolvedReq.SyntheticThinkingStyle),
		); err != nil {
			s.respondAdapterError(w, r, adapterErrInternal("could not save Cursor reply", err))

			return
		}
	}

	usage := result.Usage
	if resolvedReq.ContextBudget.InputTokens > 0 {
		usage.MaxTokens = resolvedReq.ContextBudget.InputTokens
	}

	if merged.Usage != nil {
		merged.Usage.MaxTokens = usage.MaxTokens
	}

	mergedBody, err := adapteropenai.MarshalDocumentedChatResponse(merged)
	if err != nil {
		s.log.WarnContext(
			ctx,
			"adapter.codex.collect_marshal_failed",
			"concern",
			"adapter.providers.codex.request",
			"err",
			err,
		)

		return
	}

	writeJSON(w, mergedBody)
	result.Usage = usage
	s.logCodexProviderCompletion(ctx, resolvedReq, reqID, started, result, false)
}

func codexRunResult(result adapterprovider.Result) adaptercodex.RunResult {
	var runResult adaptercodex.RunResult
	runResult.Usage = result.Usage
	runResult.FinishReason = normalizedProviderFinishReason(result)
	runResult.ReasoningSignaled = result.ReasoningSignaled
	runResult.ReasoningVisible = result.ReasoningVisible
	runResult.DerivedCacheCreationTokens = result.DerivedCacheCreationTokens
	runResult.ToolCallCount = result.ToolCallCount
	runResult.ToolCallNames = result.ToolCallNames
	runResult.HasSubagentToolCall = result.HasSubagentToolCall

	return runResult
}

func (s *Server) logCodexProviderCompletion(
	ctx context.Context,
	resolved adapterresolver.ResolvedRequest,
	reqID string,
	started time.Time,
	result adapterprovider.Result,
	stream bool,
) {
	alias := resolvedRequestAlias(&resolved)
	usage := result.Usage
	finishReason := normalizedProviderFinishReason(result)
	corr := correlation.FromContext(ctx)
	completedAttrs := codexCompletedAttrs(
		reqID,
		alias,
		usage,
		result,
		finishReason,
		clock.Since(started).Milliseconds(),
		stream,
	)
	completedAttrs = append(completedAttrs, corr.Attrs()...)
	s.log.LogAttrs(
		ctx,
		slog.LevelInfo,
		"adapter.chat.completed",
		append([]slog.Attr{slog.String("concern", "adapter.chat.render")}, completedAttrs...)...,
	)
	adapterruntime.LogTerminal(
		s.log,
		ctx,
		s.deps.RequestEvents,
		adapterruntime.RequestEvent{
			Stage:                      adapterruntime.RequestStageCompleted,
			Provider:                   "codex_direct",
			Backend:                    resolved.Provider.String(),
			RequestID:                  reqID,
			ExecutionID:                adapterruntime.ExecutionIDFromContext(ctx),
			Alias:                      alias,
			ModelID:                    alias,
			Stream:                     stream,
			FinishReason:               finishReason,
			TokensIn:                   usage.PromptTokens,
			TokensOut:                  usage.CompletionTokens,
			CacheReadTokens:            usage.CachedTokens(),
			CacheCreationTokens:        usage.WrittenTokens(),
			CacheReadReported:          usage.PromptTokensDetails != nil,
			CacheCreationReported:      usage.CacheWritesReported(),
			ReasoningTokens:            usage.ReportedReasoningTokens(),
			DerivedCacheCreationTokens: result.DerivedCacheCreationTokens,
			ToolCallCount:              result.ToolCallCount,
			ToolCallNames:              result.ToolCallNames,
			HasSubagentToolCall:        result.HasSubagentToolCall,
			DurationMs:                 clock.Since(started).Milliseconds(),
			Correlation:                corr,
			Err:                        "",
		},
	)
}

func (s *Server) logCodexProviderError(
	ctx context.Context,
	reqID string,
	alias string,
	aerr *adapterError,
	streamHeadersWritten bool,
) {
	s.log.LogAttrs(
		ctx,
		slog.LevelWarn,
		"adapter.codex.provider_error_mapped",
		slog.String("concern", "adapter.providers.codex.errors"),
		slog.String("request_id", reqID),
		slog.String("alias", alias),
		slog.Int("status", aerr.HTTPStatus),
		slog.String("error_class", string(aerr.Class)),
		slog.String("error_code", aerr.Code),
		slog.String("error_param", aerr.Param),
		slog.Bool("stream_headers_written", streamHeadersWritten),
	)
}

func (s *Server) logCodexProviderTerminalFailure(
	ctx context.Context,
	resolvedReq adapterresolver.ResolvedRequest,
	reqID string,
	started time.Time,
	runErr error,
	stream bool,
) {
	alias := resolvedRequestAlias(&resolvedReq)
	adapterruntime.LogTerminal(
		s.log,
		ctx,
		s.deps.RequestEvents,
		adapterruntime.RequestEvent{
			Stage:       adapterruntime.RequestStageFailed,
			Provider:    "codex_direct",
			Backend:     resolvedReq.Provider.String(),
			RequestID:   reqID,
			ExecutionID: adapterruntime.ExecutionIDFromContext(ctx),
			Alias:       alias,
			ModelID:     alias,
			Stream:      stream,
			DurationMs:  clock.Since(started).Milliseconds(),
			Err:         runErr.Error(),
			FinishReason:

			// codexProviderAdapterError maps a codex provider error to the
			// Cursor-safe adapterError shape. Codex must never surface
			// HTTP 5xx + server_error to Cursor; all non-2xx returns flow through
			// mapUpstreamForFamily. Schema violations are detected by message
			// pattern (missing_required_parameter / [ObjectParam] / unknown
			// parameter) so the operator sees a meaningful diagnostic instead of
			// the generic upstream_failed.
			"",
			TokensIn:                   0,
			TokensOut:                  0,
			CacheReadTokens:            0,
			CacheCreationTokens:        0,
			ReasoningTokens:            nil,
			CacheReadReported:          false,
			CacheCreationReported:      false,
			DerivedCacheCreationTokens: 0,
			ToolCallCount:              0,
			ToolCallNames:              nil,
			HasSubagentToolCall:        false,
			Correlation: correlation.
				Context{
				TraceID:            "",
				SpanID:             "",
				ParentSpanID:       "",
				RequestID:          "",
				IdentityAttributes: nil,
			},
		},
	)
}

func codexProviderAdapterError(err error) *adapterError {
	if policyRejection, ok := errors.AsType[*adaptercodex.PolicyRejectionError](err); ok {
		aerr := mapUpstreamForFamily(
			adapterRouteOpenAI,
			adapterresolver.ProviderCodex.String(),
			0,
			upstreamClassPolicyRejected,
			"",
			policyRejection.Error(),
		)
		aerr.Cause = err

		return aerr
	}

	var contextErr *adaptercodex.ContextWindowError
	if errors.As(err, &contextErr) {
		aerr := mapUpstreamForFamily(
			adapterRouteOpenAI,
			adapterresolver.ProviderCodex.String(),
			0,
			upstreamClassContextLengthExceeded,
			"",
			contextErr.Message,
		)
		aerr.Cause = err

		return aerr
	}

	var unsupportedModelErr *adaptercodex.UnsupportedModelError
	if errors.As(err, &unsupportedModelErr) {
		aerr := mapUpstreamForFamily(
			adapterRouteOpenAI,
			adapterresolver.ProviderCodex.String(),
			0,
			upstreamClassModelNotSupported,
			"",
			unsupportedModelErr.Error(),
		)
		aerr.Cause = err

		return aerr
	}

	// An upstream non-2xx carries its body snippet on a typed error whose
	// Error() is snippet-free for logs; fold the snippet into the client
	// message here, the one place that builds the Cursor-facing envelope.
	message := err.Error()
	upstreamStatus := 0
	var upstreamStatusErr *adaptercodex.UpstreamStatusError
	if errors.As(err, &upstreamStatusErr) {
		message = upstreamStatusErr.ClientMessage()
		upstreamStatus = upstreamStatusErr.Status
	}

	codeClass := codexClassifyError(message)
	if upstreamStatus >= http.StatusBadRequest && codeClass == upstreamClassServerError {
		codeClass = anthropicCodeClassForStatus(upstreamStatus)
	}

	aerr := mapUpstreamForFamily(
		adapterRouteOpenAI,
		adapterresolver.ProviderCodex.String(),
		upstreamStatus,
		codeClass,
		"",
		message,
	)
	aerr.Cause = err
	if upstreamStatusErr != nil {
		aerr.preserveUpstream([]byte(upstreamStatusErr.Snippet), upstreamStatusErr.RetryAfter)
	}

	return aerr
}

// codexClassifyError detects schema violations and other recognizable
// classes from the upstream message pattern. Codex emits messages
// like "[ObjectParam] [input[5].summary] [missing_required_parameter]"
// when the adapter forwards a malformed Reasoning item; classifying
// these explicitly so the chat transcript shows
// upstream_malformed_request instead of the generic upstream_failed.
func codexClassifyError(message string) upstreamCodeClass {
	if adaptercodex.IsContextWindowMessage(message) {
		return upstreamClassContextLengthExceeded
	}

	if adaptercodex.IsUnsupportedModelMessage(message) {
		return upstreamClassModelNotSupported
	}

	lowered := strings.ToLower(message)
	if strings.Contains(lowered, "missing_required_parameter") ||
		strings.Contains(lowered, "[objectparam]") ||
		strings.Contains(lowered, "unknown parameter") {
		return upstreamClassSchemaViolation
	}

	return upstreamClassServerError
}
