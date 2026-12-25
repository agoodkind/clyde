package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	adaptercompat "goodkind.io/clyde/internal/adapter/compat"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterrender "goodkind.io/clyde/internal/adapter/render"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/clydeingress"
	"goodkind.io/gklog/correlation"
	"goodkind.io/gklog/trace"
)

var errResponsesProjectionInputRequired = errors.New("input is required")

// handleResponses serves POST /v1/responses. It parses the typed
// Responses request, projects it into the shared ChatRequest the resolve
// pipeline consumes, runs the same resolve + preflight the chat path
// runs, then dispatches to the resolved provider with a Responses writer
// so the provider's normalized event stream renders as the Responses
// response object (non-streaming) or the Responses SSE sequence
// (streaming). It reuses the OpenAI route family, so pre-headers errors
// flow through the existing OpenAI error boundary.
func (s *Server) handleResponses(ctx context.Context, hctx *handlerCtx) (err error) {
	defer trace.Op(ctx, "adapter.openai.responses")(&err)
	started := clock.Now()
	w := hctx.Writer
	r := hctx.Request
	if r.Method != http.MethodPost {
		return newAdapterError(adapterErrorMethodNotAllowed, "POST required")
	}

	corr := hctx.Correlation
	reqID := corr.RequestID
	clydeingress.SetHTTPHeaders(corr, w.Header())

	upload, readErr := openResponsesUpload(w, r, s.cfg.ChatRequestBodyLimit())
	if readErr != nil {
		return readErr
	}

	if upload.decoder != nil {
		defer upload.decoder.Close()
	}

	model, probeErr := s.streamableModel(ctx, r, upload)
	if probeErr != nil {
		return probeErr
	}

	if model != "" {
		upload.wire = nil
		recorder, captureErr := s.beginStreamedCapture(ctx, hctx)
		if captureErr != nil {
			return adapterErrInternal("prepare request capture", captureErr)
		}

		var source io.Reader = upload
		if recorder != nil {
			defer func() { recorder.finish(ctx, hctx, started, err) }()
			source = io.TeeReader(source, recorder)
		}

		return s.streamResponses(ctx, hctx, model, source)
	}

	wireBody, body, readErr := upload.buffered()
	if readErr != nil {
		return readErr
	}

	if capW := s.beginIngressCapture(hctx); capW != nil {
		w = hctx.Writer
		defer func() {
			s.finishIngressCapture(capW, hctx.Correlation, r, wireBody, started, err)
		}()
	}

	handledNative, nativeErr := s.tryDispatchNativeCodexResponses(
		ctx,
		w,
		r,
		reqID,
		wireBody,
		body,
		corr,
	)
	if nativeErr != nil {
		return nativeErr
	}

	if handledNative {
		return nil
	}

	rr, parseErr := adapteropenai.UnmarshalResponsesRequest(body)
	if parseErr != nil {
		return adapterErrInvalidJSON("invalid JSON: "+parseErr.Error(), parseErr)
	}

	return s.dispatchResponsesInput(ctx, hctx, rr, nil, wireBody, body)
}

func (s *Server) dispatchResponsesInput(
	ctx context.Context,
	hctx *handlerCtx,
	responseRequest adapteropenai.ResponsesRequest,
	messages []ChatMessage,
	wireBody []byte,
	body []byte,
) error {
	writer, request, corr := hctx.Writer, hctx.Request, hctx.Correlation
	reqID := corr.RequestID
	responseID := responsesResponseID(reqID)
	if rejected := adaptercompat.RejectedParam(
		func(param string) int { return int(responseRequest.Fields.Presence(param)) },
	); rejected != "" {
		return adapterErrInvalidRequest(rejected+" is not supported by Clyde", nil)
	}

	req, droppedTools, projectionErr := projectResponsesRequest(responseRequest, messages)
	if projectionErr != nil {
		return projectionErr
	}

	forceStreamUsageOptIn(&req)

	resolvedReq, resolverErr := resolveResponsesRequest(
		openAIIngressSurface(ctx),
		req,
		adapterresolver.NewModelRegistryAdapter(s.modelRegistry()),
	)
	if resolverErr != nil {
		return nativeResponsesResolverError(resolverErr)
	}

	if body == nil && !s.canStreamResponses(resolvedReq.Provider) {
		return adapterErrInvalidRequest("model routing changed during upload", nil)
	}

	resolvedReq.RequestID = reqID
	resolvedReq.Correlation = corr
	resolvedReq.Responses = &responseRequest
	resolvedReq.ResponsesFields = responseRequest.Fields
	if openAIIngressSurface(ctx) == adapterresolver.IngressCursor && s.ingress != nil {
		ctx, request, corr = s.applyResponsesCursorIdentity(ctx, request, corr, req, &resolvedReq)
		hctx.Request = request
		hctx.Correlation = corr
	}

	if validateErr := s.validateResponsesDispatch(
		ctx,
		request,
		&req,
		&responseRequest,
		droppedTools,
		&resolvedReq,
		reqID,
	); validateErr != nil {
		return validateErr
	}

	if resolvedReq.Provider == adapterresolver.ProviderPassthrough {
		s.forwardPassthroughResponsesWire(writer, request, reqID, &resolvedReq, wireBody, body)

		return nil
	}

	warnings := responsesCompatibilityWarnings(
		ctx,
		responseRequest,
		resolvedReq.Provider,
		droppedTools,
	)
	s.dispatchResolvedResponsesWithID(
		writer,
		request,
		req,
		reqID,
		responseID,
		body,
		resolvedReq,
		warnings,
	)

	return nil
}

// responsesCompatibilityWarnings computes compatibility warnings for the Cursor
// listener. The generic OpenAI listener rejects those fields before dispatch.
func responsesCompatibilityWarnings(
	ctx context.Context,
	rr adapteropenai.ResponsesRequest,
	provider adapterresolver.ProviderID,
	droppedTools []string,
) adaptercompat.WarningSet {
	if listenerFollowsDocumentedContract(ctx) {
		return adaptercompat.WarningSet{}
	}

	warningValues := adaptercompat.ResponsesWarningValues{N: rr.N, ToolChoice: rr.ToolChoice}

	return adaptercompat.ComputeWarningsFromResponsesPresence(
		func(param string) int { return int(rr.Fields.Presence(param)) },
		warningValues,
		provider,
		adaptercompat.EndpointResponses,
		droppedTools,
	)
}

func (s *Server) validateResponsesDispatch(
	ctx context.Context,
	r *http.Request,
	req *ChatRequest,
	rr *adapteropenai.ResponsesRequest,
	droppedTools []string,
	resolvedReq *adapterresolver.ResolvedRequest,
	reqID string,
) error {
	if overrideErr := s.applyBackendOverride(r, *req, resolvedReq, reqID); overrideErr != nil {
		return overrideErr
	}

	if providerErr := s.ensureProviderAllowed(ctx, resolvedReq.Provider); providerErr != nil {
		return providerErr
	}

	if listenerFollowsDocumentedContract(ctx) {
		if rejectErr := documentedResponsesRejection(
			*rr,
			resolvedReq.Provider,
			droppedTools,
		); rejectErr != nil {
			return rejectErr
		}
	}

	if preErr := s.preflightChat(ctx, req, resolvedReq, reqID); preErr != nil {
		return preErr
	}

	return nil
}

// handleResponses runs documentedResponsesRejection on the generic OpenAI
// listener before any provider request starts. The Cursor listener returns
// compatibility warnings for the same fields instead.
func documentedResponsesRejection(
	rr adapteropenai.ResponsesRequest,
	provider adapterresolver.ProviderID,
	droppedTools []string,
) *adapterError {
	values := adaptercompat.ResponsesRequestValues{
		N:             rr.N,
		ToolChoice:    rr.ToolChoice,
		Temperature:   rr.Temperature,
		TopP:          rr.TopP,
		TopLogprobs:   rr.TopLogprobs,
		Background:    rr.Background,
		Store:         rr.Store,
		ParallelTools: rr.ParallelTools,
		Truncation:    rr.Truncation,
		ServiceTier:   rr.ServiceTier,
		UnknownKeys:   rr.Fields.UnknownResponsesKeys(),
	}
	presenceFor := func(param string) int { return int(rr.Fields.Presence(param)) }
	rejection, rejected := adaptercompat.ResponsesRejection(
		presenceFor,
		values,
		provider,
		droppedTools,
	)
	if !rejected {
		return nil
	}

	return adapterErrRejectedParameter(rejection)
}

func (s *Server) tryDispatchNativeCodexResponses(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	requestID string,
	wireBody []byte,
	decodedBody []byte,
	corr correlation.Context,
) (bool, error) {
	raw, model, native := nativeCodexResponsesRequest(wireBody, decodedBody, r.Header, corr)
	if !native {
		return false, nil
	}

	decodedRaw := raw
	decodedRaw.Body = decodedBody
	rr, parseErr := adapteropenai.UnmarshalResponsesRequest(decodedBody)
	if parseErr != nil {
		return false, adapterErrInvalidJSON("invalid JSON: "+parseErr.Error(), parseErr)
	}

	if rejected := adaptercompat.RejectedParam(
		func(param string) int { return int(rr.Fields.Presence(param)) },
	); rejected != "" {
		return false, adapterErrInvalidRequest(rejected+" is not supported by Clyde", nil)
	}

	req, _, projectionErr := responsesRequestToChatRequest(rr)
	if projectionErr != nil {
		if !errors.Is(projectionErr, errResponsesProjectionInputRequired) ||
			(!adaptercodex.IsRawResponsesV1CompactionRequest(raw) &&
				!adaptercodex.HasRawResponsesNativeContinuationItem(decodedRaw)) {
			return false, projectionErr
		}

		var rawCompactionRequest ChatRequest
		rawCompactionRequest.Model = model
		req = rawCompactionRequest
	}

	forceStreamUsageOptIn(&req)
	resolvedReq, resolverErr := resolveResponsesRequest(
		openAIIngressSurface(ctx),
		req,
		adapterresolver.NewModelRegistryAdapter(s.modelRegistry()),
	)
	if resolverErr != nil {
		return false, nativeResponsesResolverError(resolverErr)
	}

	resolvedReq.RequestID = requestID
	resolvedReq.Correlation = corr
	resolvedReq.Responses = &rr
	resolvedReq.ResponsesFields = rr.Fields
	if overrideErr := s.applyBackendOverride(r, req, &resolvedReq, requestID); overrideErr != nil {
		return false, overrideErr
	}

	if providerErr := s.ensureProviderAllowed(ctx, resolvedReq.Provider); providerErr != nil {
		return false, providerErr
	}

	if resolvedReq.Provider != adapterresolver.ProviderCodex {
		return false, nil
	}

	if preErr := s.preflightChat(ctx, &req, &resolvedReq, requestID); preErr != nil {
		return false, preErr
	}

	resolvedRaw, resolvedBody, rewriteErr := rewriteNativeCodexResponsesModel(
		raw,
		decodedRaw,
		decodedBody,
		model,
		resolvedReq.Model,
	)
	if rewriteErr != nil {
		return false, rewriteErr
	}

	transformedRaw, compactionTransformer, v2Plan, v2Recovery := prepareNativeCodexResponsesCompaction(
		resolvedRaw,
		resolvedBody,
		s.deps.RawResponsesCompaction,
		s.compactionV2,
	)
	s.dispatchNativeCodexResponses(
		w,
		r,
		requestID,
		transformedRaw,
		resolvedReq,
		compactionTransformer,
		v2Plan,
		v2Recovery,
	)

	return true, nil
}

func rewriteNativeCodexResponsesModel(
	raw adaptercodex.RawResponsesRequest,
	decodedRaw adaptercodex.RawResponsesRequest,
	decodedBody []byte,
	model string,
	resolvedModel string,
) (adaptercodex.RawResponsesRequest, []byte, error) {
	if model == resolvedModel {
		return raw, decodedBody, nil
	}

	rewrittenRaw, rawErr := decodedRaw.MarshalWithModel(resolvedModel)
	if rawErr != nil {
		return adaptercodex.RawResponsesRequest{}, nil, adapterErrInvalidRequest(
			rawErr.Error(),
			rawErr,
		)
	}

	resolvedBody := rewrittenRaw.Body
	forwardBody, encoded := encodeNativeResponsesBody(
		resolvedBody,
		raw.Header.Get("Content-Encoding"),
	)
	if !encoded {
		return adaptercodex.RawResponsesRequest{}, nil, adapterErrInvalidRequest(
			"failed to encode resolved Responses request",
			nil,
		)
	}

	rewrittenRaw.Body = forwardBody

	return rewrittenRaw, resolvedBody, nil
}

func nativeResponsesResolverError(resolverErr error) *adapterError {
	var invalidRequestErr *adapterresolver.InvalidRequestError
	if errors.As(resolverErr, &invalidRequestErr) {
		return adapterErrInvalidRequest(invalidRequestErr.Error(), resolverErr)
	}

	return adapterErrModelNotFound(resolverErr.Error())
}

// forwardPassthroughResponsesWire retains native request compression when no
// rewrite is required, and re-encodes a rewritten model under that encoding.
func (s *Server) forwardPassthroughResponsesWire(
	w http.ResponseWriter,
	r *http.Request,
	reqID string,
	req *adapterresolver.ResolvedRequest,
	wireBody []byte,
	decodedBody []byte,
) {
	baseURL, apiKey, modelOverride, upstreamLabel, targetErr := passthroughUpstreamTarget(req)
	if targetErr != nil {
		s.respondAdapterError(w, r, targetErr)
		return
	}

	contentEncoding := r.Header.Get("Content-Encoding")
	body := wireBody
	if !nativeResponsesZstdEncoded(contentEncoding) {
		body = decodedBody
		contentEncoding = ""
	}

	var effort string
	if req.Responses != nil && req.Responses.Reasoning != nil {
		requested := req.Responses.Reasoning.Effort
		if requested != "" && requested != req.ProviderEffort().String() {
			effort = req.ProviderEffort().String()
		}
	}

	if modelOverride != "" || effort != "" {
		rewrittenBody := passthroughResponsesBody(decodedBody, modelOverride, effort)
		encodedBody, encoded := encodeNativeResponsesBody(rewrittenBody, contentEncoding)
		if !encoded {
			s.respondAdapterError(
				w,
				r,
				adapterErrInvalidRequest("failed to encode passthrough Responses request", nil),
			)

			return
		}

		body = encodedBody
	}

	streamRequested := passthroughBodyStreamRequested(decodedBody)
	s.forwardPassthroughHTTP(
		w,
		r,
		req,
		passthroughForwardOptions{
			requestID:           reqID,
			endpointPath:        "/responses",
			baseURL:             baseURL,
			apiKey:              apiKey,
			upstreamLabel:       upstreamLabel,
			body:                body,
			contentEncoding:     contentEncoding,
			streamRequested:     streamRequested,
			streamIncrementally: true,
			preserveCorrelation: true,
			rawChatRequest:      nil,
			jsonSpec:            JSONResponseSpec{Mode: "", SchemaName: "", Schema: nil},
		},
	)
}

func nativeCodexResponsesRequest(
	wireBody []byte,
	decodedBody []byte,
	header http.Header,
	corr correlation.Context,
) (adaptercodex.RawResponsesRequest, string, bool) {
	var request struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(decodedBody, &request); err != nil ||
		strings.TrimSpace(request.Model) == "" {
		var zero adaptercodex.RawResponsesRequest
		return zero, "", false
	}

	raw := adaptercodex.RawResponsesRequest{
		Body:        decodedBody,
		Header:      header.Clone(),
		RequestID:   corr.RequestID,
		Correlation: corr,
		Stream:      request.Stream,
	}
	if !raw.HasValidTurnMetadata() {
		var zero adaptercodex.RawResponsesRequest
		return zero, "", false
	}

	raw.Body = wireBody

	return raw, request.Model, true
}

func (s *Server) dispatchNativeCodexResponses(
	w http.ResponseWriter,
	r *http.Request,
	requestID string,
	raw adaptercodex.RawResponsesRequest,
	resolved adapterresolver.ResolvedRequest,
	compactionTransformer *adaptercodex.RawResponsesCompactionTransformer,
	v2Plan *adaptercodex.RawResponsesCompactionV2Plan,
	v2Recovery *adaptercodex.RawResponsesCompactionV2Recovery,
) {
	if s.codexProvider == nil {
		if v2Recovery != nil {
			v2Recovery.ReleaseRecovery()
		}

		s.respondAdapterError(
			w,
			r,
			codexProviderAdapterError(adaptercodex.ErrCodexProviderNotConfigured),
		)

		return
	}

	ctx, lifecycle := s.beginProviderRequestLifecycle(
		r.Context(),
		&resolved,
		"direct",
		requestID,
		resolved.Model,
		raw.Stream,
	)
	egressCtx, releaseEgress := s.codexRawResponsesEgressContext(ctx, requestID)
	defer releaseEgress("codex.raw_responses.done")
	response, err := s.codexProvider.OpenRawResponses(egressCtx, raw)
	if err != nil {
		if v2Recovery != nil {
			v2Recovery.ReleaseRecovery()
		}

		var result adapterprovider.Result
		lifecycle.terminal(ctx, result, err)
		s.respondAdapterError(w, r, codexProviderAdapterError(err))

		return
	}

	if response.StatusCode >= http.StatusMultipleChoices &&
		openAIIngressSurface(ctx) == adapterresolver.IngressCursor {
		defer func() { _ = response.Body.Close() }()
		if v2Recovery != nil {
			v2Recovery.ReleaseRecovery()
		}

		s.rejectNativeResponse(ctx, w, r, response, lifecycle)

		return
	}

	streamingResponse := strings.Contains(
		strings.ToLower(response.Header.Get("Content-Type")),
		"text/event-stream",
	) ||
		(raw.Stream && response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices)
	if compactionTransformer != nil {
		response = transformNativeCodexCompactionResponse(
			response,
			compactionTransformer,
			streamingResponse,
		)
	}

	if v2Plan != nil {
		response = adaptercodex.ObserveRawResponsesCompactionV2Response(
			response,
			*v2Plan,
			s.compactionV2,
		)
	}

	v2Transformer := adaptercodex.NewRawResponsesCompactionV2FinalAnswerTransformer(raw, v2Recovery)
	if v2Transformer != nil {
		response = transformNativeCodexCompactionResponse(
			response,
			v2Transformer,
			streamingResponse,
		)
	}

	s.copyNativeResponses(
		ctx,
		w,
		response,
		lifecycle,
		streamingResponse,
		v2Plan,
		v2Recovery,
		v2Transformer,
	)
}

func (s *Server) rejectNativeResponse(
	ctx context.Context,
	writer http.ResponseWriter,
	request *http.Request,
	response *http.Response,
	lifecycle *providerRequestLifecycle,
) {
	snippet, readErr := io.ReadAll(io.LimitReader(response.Body, passthroughModelLookupLimit))
	if readErr != nil {
		s.log.WarnContext(ctx, "adapter.codex.error_body_read_failed", "err", readErr)
	}

	failure := &adaptercodex.UpstreamStatusError{
		Status:     response.StatusCode,
		Snippet:    string(snippet),
		RetryAfter: response.Header.Get("Retry-After"),
	}
	var result adapterprovider.Result

	lifecycle.terminal(ctx, result, failure)
	s.respondAdapterError(writer, request, codexProviderAdapterError(failure))
}

func (s *Server) copyNativeResponses(
	ctx context.Context,
	writer http.ResponseWriter,
	response *http.Response,
	lifecycle *providerRequestLifecycle,
	streamingResponse bool,
	v2Plan *adaptercodex.RawResponsesCompactionV2Plan,
	v2Recovery *adaptercodex.RawResponsesCompactionV2Recovery,
	v2Transformer *adaptercodex.RawResponsesCompactionTransformer,
) {
	defer func() { _ = response.Body.Close() }()
	if streamingResponse {
		lifecycle.streamOpened(ctx)
	}

	copyResult, copyErr := s.copyPassthroughResponse(ctx, writer, response, streamingResponse)
	responseSucceeded := response.StatusCode >= http.StatusOK &&
		response.StatusCode < http.StatusMultipleChoices
	if copyErr == nil && responseSucceeded && v2Plan != nil {
		adaptercodex.ArmRawResponsesCompactionV2Response(response)
	}

	if copyErr != nil && v2Plan != nil {
		adaptercodex.ReleaseRawResponsesCompactionV2Response(response)
	}

	if v2Recovery != nil {
		if copyErr == nil && responseSucceeded && v2Transformer != nil &&
			v2Transformer.DidMutateResponse() {
			v2Recovery.CompleteRecovery()
		} else {
			v2Recovery.ReleaseRecovery()
		}
	}

	terminalErr := copyErr
	if terminalErr == nil && !responseSucceeded {
		terminalErr = &adaptercodex.UpstreamStatusError{
			RetryAfter: response.Header.Get("Retry-After"),
			Status:     response.StatusCode,
			Snippet:    strings.TrimSpace(string(copyResult.body)),
		}
	}

	var result adapterprovider.Result
	lifecycle.terminal(ctx, result, terminalErr)
	if copyErr != nil {
		s.log.WarnContext(
			ctx,
			"adapter.codex.raw_responses.copy_failed",
			"concern",
			"adapter.providers.codex.request",
			"err",
			copyErr,
		)
	}
}

// responsesRequestToChatRequest projects a typed Responses request into
// the ChatRequest the shared resolve pipeline consumes. It carries the
// model, streaming flag, reasoning, sampling, and Responses input fields
// through unchanged, folds `input` into messages, and prepends
// `instructions` as a system message. It splits the raw Responses tools
// array leniently, keeping client function tools and returning the type
// labels of any built-in or custom tools it dropped so the caller can
// warn about them.
func responsesRequestToChatRequest(
	rr adapteropenai.ResponsesRequest,
) (ChatRequest, []string, *adapterError) {
	return projectResponsesRequest(rr, nil)
}

func projectResponsesRequest(
	rr adapteropenai.ResponsesRequest,
	messages []ChatMessage,
) (ChatRequest, []string, *adapterError) {
	if strings.TrimSpace(rr.Model) == "" {
		return ChatRequest{}, nil, adapterErrInvalidRequest("model is required", nil)
	}

	if len(rr.DiscoveredTools) == 0 && len(rr.Input) > 0 {
		rr.DiscoveredTools = adapteropenai.ExtractDiscoveredToolsFromInput(rr.Input)
	}

	functionTools, droppedTools := adapteropenai.SplitResponsesToolsWithDiscovered(
		rr.Tools,
		rr.DiscoveredTools,
	)
	req := ChatRequest{
		Model:                rr.Model,
		Messages:             messages,
		Input:                rr.Input,
		Stream:               rr.Stream != nil && *rr.Stream,
		StreamOptions:        nil,
		ReasoningEffort:      "",
		Reasoning:            rr.Reasoning,
		Tools:                functionTools,
		ToolChoice:           rr.ToolChoice,
		Functions:            nil,
		FunctionCall:         nil,
		N:                    0,
		User:                 responsesString(rr.User),
		Temperature:          rr.Temperature,
		TopP:                 rr.TopP,
		MaxTokens:            rr.MaxTokens,
		MaxComplTokens:       rr.MaxCompletionTokens,
		MaxOutputTokens:      rr.MaxOutputTokens,
		PresencePenalty:      nil,
		FrequencyPenalty:     nil,
		LogitBias:            nil,
		Logprobs:             nil,
		TopLogprobs:          nil,
		Stop:                 rr.Stop,
		Seed:                 nil,
		ResponseFormat:       nil,
		Audio:                nil,
		Modalities:           nil,
		ParallelTools:        rr.ParallelTools,
		Store:                rr.Store,
		Metadata:             rr.Metadata,
		Include:              rr.Include,
		ServiceTier:          responsesString(rr.ServiceTier),
		Text:                 rr.Text,
		Truncation:           responsesString(rr.Truncation),
		PromptCacheRetention: responsesString(rr.PromptCacheRetention),
	}

	// The Responses input may be a bare JSON string (a single user turn)
	// or the array-of-items shape normalizeRequestMessages folds. Handle
	// the string form here; leave the array form for the shared folder.
	trimmed := strings.TrimSpace(string(rr.Input))
	if len(trimmed) > 0 && trimmed[0] == '"' {
		req.Input = nil
		req.Messages = []ChatMessage{responsesUserMessage(json.RawMessage(trimmed))}
	}

	if normErr := normalizeRequestMessages(&req); normErr != nil {
		var aerr *adapterError
		if errors.As(normErr, &aerr) {
			return ChatRequest{}, nil, aerr
		}

		return ChatRequest{}, nil, adapterErrInvalidRequest(normErr.Error(), normErr)
	}

	if instructions := responsesString(rr.Instructions); strings.TrimSpace(instructions) != "" {
		req.Messages = append([]ChatMessage{responsesSystemMessage(instructions)}, req.Messages...)
	}

	if len(req.Messages) == 0 {
		return ChatRequest{}, nil, adapterErrInvalidRequest(
			errResponsesProjectionInputRequired.Error(),
			errResponsesProjectionInputRequired,
		)
	}

	return req, droppedTools, nil
}

func responsesString(value *string) string {
	if value == nil {
		return ""
	}

	return *value
}

// responsesSystemMessage builds the system ChatMessage the projection
// prepends from the Responses `instructions` field.
func responsesSystemMessage(instructions string) ChatMessage {
	return ChatMessage{
		Role:             "system",
		Content:          json.RawMessage(strconv.Quote(instructions)),
		Name:             "",
		ToolCalls:        nil,
		ToolCallID:       "",
		Reasoning:        "",
		ReasoningContent: "",
		Refusal:          "",
		Annotations:      nil,
		ReplayParts:      nil,
	}
}

// responsesUserMessage builds the user ChatMessage the projection uses
// when Responses `input` arrives as a bare JSON string.
func responsesUserMessage(content json.RawMessage) ChatMessage {
	return ChatMessage{
		Role:             "user",
		Content:          content,
		Name:             "",
		ToolCalls:        nil,
		ToolCallID:       "",
		Reasoning:        "",
		ReasoningContent: "",
		Refusal:          "",
		Annotations:      nil,
		ReplayParts:      nil,
	}
}

// responsesResponseID derives the stable resp_ id from the correlation
// request id so the streamed events and the terminal object share one
// id without calling rand directly.
func responsesResponseID(reqID string) string {
	core := strings.TrimPrefix(reqID, "chatcmpl-")
	if core == "" {
		core = reqID
	}

	return "resp_" + core
}

func (s *Server) dispatchResolvedResponsesWithID(
	w http.ResponseWriter,
	r *http.Request,
	req ChatRequest,
	reqID string,
	responseID string,
	body []byte,
	resolvedReq adapterresolver.ResolvedRequest,
	warnings adaptercompat.WarningSet,
) {
	if resolvedReq.Provider == adapterresolver.ProviderPassthrough {
		s.forwardPassthroughResponses(w, r, reqID, &resolvedReq, body)
		return
	}

	alias := resolvedRequestAlias(&resolvedReq)
	if !warnings.Empty() {
		for _, header := range warnings.Headers() {
			w.Header().Add("X-Clyde-Warning", header)
		}
	}

	if resolvedReq.Provider == adapterresolver.ProviderAntigravity {
		if err := s.prepareResponsesReplay(r, &resolvedReq); err != nil {
			s.respondAdapterError(w, r, adapterErrInternal("could not prepare tool replay", err))

			return
		}
	}

	providerContext := responsesProviderContext(r.Context(), resolvedReq)
	prepared, prepareErr := s.prepareResponsesProvider(providerContext, resolvedReq)
	if prepareErr != nil {
		mappedErr := responsesPreparedProviderError(
			resolvedReq.Provider,
			alias,
			resolvedReq,
			prepareErr,
		)
		mappedErr.Warnings = warnings.Slice()
		s.respondAdapterError(w, r, mappedErr)

		return
	}

	warningSlice := warnings.Slice()
	if req.Stream {
		s.dispatchResponsesStream(w, r, responseID, alias, resolvedReq, prepared, warningSlice)
		return
	}

	s.dispatchResponsesCollect(w, r, responseID, alias, resolvedReq, prepared, warningSlice)
}

// dispatchResponsesStream runs the provider with the streaming Responses
// writer. Antigravity commits headers on its first event. A provider
// error after headers have been committed surfaces as response.failed.
func (s *Server) dispatchResponsesStream(
	w http.ResponseWriter,
	r *http.Request,
	responseID string,
	alias string,
	resolvedReq adapterresolver.ResolvedRequest,
	prepared preparedResponsesProvider,
	warnings []adaptercompat.CompatibilityWarning,
) {
	ctx := responsesProviderContext(r.Context(), resolvedReq)
	writer, err := newResponsesStreamWriter(w, responseID, alias, warnings, s.log)
	if err != nil {
		s.respondAdapterError(w, r, adapterErrInternal(err.Error(), err))
		return
	}

	writer.echo = responsesEcho(resolvedReq)
	writer.requireUsageDetails = listenerFollowsDocumentedContract(ctx)

	if prepared.provider != adapterresolver.ProviderAntigravity {
		if beginErr := writer.begin(); beginErr != nil {
			s.log.LogAttrs(
				ctx,
				slog.LevelWarn,
				"adapter.responses.begin_failed",
				slog.String("concern", "adapter.chat.render"),
				slog.String("request_id", resolvedReq.RequestID),
				slog.String("model", alias),
				slog.Any("err", beginErr),
			)

			return
		}
	}

	ctx, lifecycle := s.beginProviderRequestLifecycle(
		ctx,
		&resolvedReq,
		responsesProviderPath(prepared.provider),
		resolvedReq.RequestID,
		resolvedReq.Model,
		true,
	)
	if writer.began {
		lifecycle.streamOpened(ctx)
	} else {
		writer.onBegin = func() { lifecycle.streamOpened(ctx) }
	}

	result, runErr := prepared.Execute(ctx, writer, s)
	lifecycle.terminal(ctx, result, runErr)
	if runErr != nil {
		mappedErr := responsesPreparedProviderError(prepared.provider, alias, resolvedReq, runErr)
		if !writer.began {
			mappedErr.Warnings = warnings
			s.respondAdapterError(w, r, mappedErr)

			return
		}

		contract := errorContractForListener(ctx, adapterRouteOpenAI)
		mappedErr = applyContractShape(adapterRouteOpenAI, contract, mappedErr)
		if failErr := writer.fail(mappedErr); failErr != nil {
			s.log.LogAttrs(
				ctx,
				slog.LevelWarn,
				"adapter.responses.fail_write_failed",
				slog.String("concern", "adapter.chat.render"),
				slog.String("request_id", resolvedReq.RequestID),
				slog.String("model", alias),
				slog.Any("err", failErr),
			)
		}

		return
	}

	if finishErr := writer.finish(result); finishErr != nil {
		s.log.LogAttrs(
			ctx,
			slog.LevelWarn,
			"adapter.responses.finish_failed",
			slog.String("concern", "adapter.chat.render"),
			slog.String("request_id", resolvedReq.RequestID),
			slog.String("model", alias),
			slog.Any("err", finishErr),
		)
	}
}

// dispatchResponsesCollect runs the provider with the buffering collector
// writer, then assembles the non-streaming Responses response object from
// the collected events and provider result.
func (s *Server) dispatchResponsesCollect(
	w http.ResponseWriter,
	r *http.Request,
	responseID string,
	alias string,
	resolvedReq adapterresolver.ResolvedRequest,
	prepared preparedResponsesProvider,
	warnings []adaptercompat.CompatibilityWarning,
) {
	ctx := responsesProviderContext(r.Context(), resolvedReq)
	collector := newProviderCollectorWriter()
	ctx, lifecycle := s.beginProviderRequestLifecycle(
		ctx,
		&resolvedReq,
		responsesProviderPath(prepared.provider),
		resolvedReq.RequestID,
		resolvedReq.Model,
		false,
	)
	result, runErr := prepared.Execute(ctx, collector, s)
	lifecycle.terminal(ctx, result, runErr)
	if runErr != nil {
		mappedErr := responsesPreparedProviderError(prepared.provider, alias, resolvedReq, runErr)
		mappedErr.Warnings = warnings
		s.respondAdapterError(w, r, mappedErr)

		return
	}

	collected := adapterrender.CollectMessageWithNativePatchRepresentation(
		collector.events,
		nativePatchRepresentationForResolvedCursorRoute(resolvedReq),
	)
	text, reasoning, refusal, toolCalls := collected.Text, collected.Reasoning, collected.Refusal, collected.ToolCalls
	usage := result.Usage
	// A provider that assembles the completion itself (the Anthropic
	// non-streaming path) returns the ChatResponse in result.FinalResponse and
	// writes no render events, so the collector is empty. Build the Responses
	// object from the final response in that case.
	if result.FinalResponse != nil {
		text, reasoning, refusal, toolCalls = responsesFieldsFromChatResponse(result.FinalResponse)
		if result.FinalResponse.Usage != nil {
			usage = *result.FinalResponse.Usage
		}
	}

	if listenerFollowsDocumentedContract(ctx) {
		if missing := adapteropenai.MissingResponsesUsageDetail(usage); missing != "" {
			s.respondAdapterError(
				w,
				r,
				adapterErrUpstreamFailed(
					responsesProviderPath(prepared.provider),
					"model provider omitted usage."+missing,
					nil,
				),
			)

			return
		}
	}

	status, incompleteDetails := adapteropenai.ResponsesTerminalForFinishReason(result.FinishReason)
	output := responsesOutputFromEvents(responseID, collector.events, status)
	if result.FinalResponse != nil {
		output = nil
	}

	resp := adapteropenai.BuildResponsesResponse(adapteropenai.ResponsesResponseParams{
		ID:         responseID,
		Model:      alias,
		CreatedAt:  clock.Now().Unix(),
		Status:     status,
		Text:       text,
		Reasoning:  reasoning,
		Refusal:    refusal,
		ToolCalls:  toolCalls,
		Output:     output,
		Usage:      &usage,
		ItemIDBase: responsesItemBase(responseID),
		Warnings:   warnings,
		Echo:       responsesEcho(resolvedReq),
	})
	resp.IncompleteDetails = incompleteDetails
	body, marshalErr := json.Marshal(resp)
	if marshalErr != nil {
		s.respondAdapterError(w, r, adapterErrInternal("marshal responses object", marshalErr))
		return
	}

	writeJSON(w, body)
}

func responsesEcho(
	resolvedReq adapterresolver.ResolvedRequest,
) *adapteropenai.ResponsesEcho {
	if resolvedReq.Responses == nil {
		return nil
	}

	echo := adapteropenai.NewResponsesEcho(*resolvedReq.Responses)

	return &echo
}

// responsesFieldsFromChatResponse extracts the assistant text, reasoning,
// refusal, and tool calls from a provider-assembled ChatResponse. Providers
// that build the non-streaming completion themselves (the Anthropic path)
// return it in Result.FinalResponse and write no render events, so the
// Responses object is assembled from the final response instead of the
// collected event stream.
func responsesFieldsFromChatResponse(
	resp *adapteropenai.ChatResponse,
) (text, reasoning, refusal string, toolCalls []adapteropenai.ToolCall) {
	if resp == nil || len(resp.Choices) == 0 {
		return "", "", "", nil
	}

	message := resp.Choices[0].Message
	reasoning = message.Reasoning
	if reasoning == "" {
		reasoning = message.ReasoningContent
	}

	return responsesChatMessageText(message.Content), reasoning, message.Refusal, message.ToolCalls
}

// responsesChatMessageText extracts only literal text from a string or typed
// content-part array. Non-text parts never become synthetic output markers.
func responsesChatMessageText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == jsonNullLiteral {
		return ""
	}

	if strings.HasPrefix(trimmed, `"`) {
		var text string
		if err := json.Unmarshal(raw, &text); err == nil {
			return text
		}

		return ""
	}

	var parts []adapteropenai.ContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}

	var builder strings.Builder

	for _, part := range parts {
		if part.Type == "text" {
			builder.WriteString(part.Text)
		}
	}

	return builder.String()
}
