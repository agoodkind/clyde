package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	adaptercompat "goodkind.io/clyde/internal/adapter/compat"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterrender "goodkind.io/clyde/internal/adapter/render"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/clydeingress"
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
		recorder := s.beginStreamedCapture(hctx)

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
		defer func() {
			s.finishIngressCapture(capW, hctx.Correlation, r, wireBody, started, err)
		}()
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
	input *adapteropenai.InputProjection,
	wireBody []byte,
	body []byte,
) error {
	writer, request, corr := hctx.Writer, hctx.Request, hctx.Correlation
	reqID := corr.RequestID
	if rejected := adaptercompat.RejectedParam(
		func(param string) int { return responsesProjectionPresence(responseRequest, param) },
	); rejected != "" {
		return adapterErrInvalidRequest(rejected+" is not supported by Clyde", nil)
	}

	previous, historyErr := s.restoreResponseHistory(ctx, hctx, &responseRequest)
	if historyErr != nil {
		return historyErr
	}

	if previous != nil {
		ctx = context.WithValue(ctx, responsesInputStorageKey{}, responseRequest.Input)
		request = request.WithContext(ctx)
		hctx.Request = request
		input = nil
	}

	if input == nil {
		input = new(adapteropenai.InputProjection)
	}

	req, droppedTools, projectionErr := projectResponsesRequest(responseRequest, input)
	if projectionErr != nil {
		if !errors.Is(projectionErr, errResponsesProjectionInputRequired) || body == nil ||
			previous != nil {
			return projectionErr
		}

		req.Model = responseRequest.Model
	}

	resolvedReq, resolveErr := s.resolveProjectedResponses(
		ctx,
		hctx,
		&req,
		&responseRequest,
		body == nil,
	)
	if resolveErr != nil {
		return resolveErr
	}

	if previous == nil && body != nil && !adapteropenai.ContainsFile(req.Messages, true) {
		handled, err := s.tryNativeResponses(ctx, hctx, &req, &resolvedReq, wireBody, body)
		if handled || err != nil {
			return err
		}
	}

	if projectionErr != nil {
		return projectionErr
	}

	if err := validateInput(ctx, input, &resolvedReq); err != nil {
		return err
	}

	if openAIIngressSurface(ctx) == adapterresolver.IngressCursor && s.ingress != nil {
		ctx, request, corr = s.applyResponsesCursorIdentity(ctx, request, corr, req, &resolvedReq)
		hctx.Request = request
		hctx.Correlation = corr
	}

	applyResponsesThread(request, &resolvedReq)
	request, err := s.prepareResponseTurn(ctx, request, &req, droppedTools, &resolvedReq, previous)
	if err != nil {
		return err
	}

	if resolvedReq.Provider == adapterresolver.ProviderPassthrough {
		if previous != nil {
			return previousResponseError(
				"saved response history requires a Clyde translation provider",
			)
		}

		s.forwardPassthroughResponsesWire(writer, request, reqID, &resolvedReq, wireBody, body)

		return nil
	}

	hctx.Request = request
	s.renderResponsesInput(ctx, hctx, req, body, resolvedReq, droppedTools, input.Omissions)

	return nil
}

func validateInput(
	ctx context.Context,
	input *adapteropenai.InputProjection,
	resolved *adapterresolver.ResolvedRequest,
) error {
	if resolved.Provider == adapterresolver.ProviderPassthrough {
		return nil
	}

	for _, issue := range input.Omissions {
		if issue.Required || listenerFollowsDocumentedContract(ctx) || len(input.Messages) == 0 {
			return rejectInput(issue)
		}
	}

	return nil
}

func rejectInput(issue adapteropenai.InputOmission) *adapterError {
	return adapterErrRejectedParameter(adaptercompat.Rejection{
		Code:    "invalid_parameter",
		Param:   issue.Param,
		Message: issue.Param + ": " + issue.Message,
	})
}

func (s *Server) renderResponsesInput(
	ctx context.Context,
	hctx *handlerCtx,
	req ChatRequest,
	body []byte,
	resolvedReq adapterresolver.ResolvedRequest,
	droppedTools []string,
	omissions []adapteropenai.InputOmission,
) {
	writer, request := hctx.Writer, hctx.Request
	reqID := resolvedReq.RequestID
	responseID := responsesResponseID(reqID)
	if s.savesResponses(resolvedReq.Responses) {
		responseID = newSavedResponseID()
	}

	warnings := responsesCompatibilityWarnings(
		ctx,
		*resolvedReq.Responses,
		resolvedReq.Provider,
		droppedTools,
		s.cliCapabilitiesFor(resolvedReq.Provider),
	)

	for _, issue := range omissions {
		warnings = warnings.WithOmission(issue.Param, issue.Message)
	}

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
}

func (s *Server) validateResponsesDispatch(
	ctx context.Context,
	req *ChatRequest,
	rr *adapteropenai.ResponsesRequest,
	droppedTools []string,
	resolvedReq *adapterresolver.ResolvedRequest,
	reqID string,
) error {
	if listenerFollowsDocumentedContract(ctx) {
		check := *rr
		if s.deps.Responses.Dir != "" && s.token != "" {
			check.Store = new(false)
		}

		if rejectErr := documentedResponsesRejection(
			check,
			resolvedReq.Provider,
			droppedTools,
			s.cliCapabilitiesFor(resolvedReq.Provider),
		); rejectErr != nil {
			return rejectErr
		}
	}

	if err := s.resolveFiles(ctx, req, resolvedReq); err != nil {
		return err
	}

	if preErr := s.preflightChat(ctx, req, resolvedReq, reqID); preErr != nil {
		return preErr
	}

	return nil
}

func (s *Server) resolveProjectedResponses(
	ctx context.Context,
	hctx *handlerCtx,
	request *ChatRequest,
	input *adapteropenai.ResponsesRequest,
	streamed bool,
) (adapterresolver.ResolvedRequest, error) {
	forceStreamUsageOptIn(request)
	resolved, err := resolveResponsesRequest(
		openAIIngressSurface(ctx),
		*request,
		adapterresolver.NewModelRegistryAdapter(s.modelRegistry()),
	)
	if err != nil {
		return resolved, nativeResponsesResolverError(err)
	}

	resolved.RequestID = hctx.Correlation.RequestID
	resolved.Correlation = hctx.Correlation
	resolved.Responses = input
	resolved.ResponsesFields = input.Fields
	if err := s.applyBackendOverride(
		hctx.Request,
		*request,
		&resolved,
		resolved.RequestID,
	); err != nil {
		return resolved, err
	}

	if err := s.ensureProviderAllowed(ctx, resolved.Provider); err != nil {
		return resolved, err
	}

	if streamed && !s.canStreamResponses(resolved.Provider) {
		return resolved, adapterErrInvalidRequest("model routing changed during upload", nil)
	}

	return resolved, nil
}

type nativeResponsesProvider interface {
	MatchNativeResponses(header http.Header, decoded []byte) (native, standalone bool)
	ServeNativeResponses(
		ctx context.Context,
		request adapterprovider.NativeRequest,
		deliver func(adapterprovider.NativeResponse) bool,
	) error
}

func (s *Server) tryNativeResponses(
	ctx context.Context,
	hctx *handlerCtx,
	req *ChatRequest,
	resolved *adapterresolver.ResolvedRequest,
	wire []byte,
	decoded []byte,
) (bool, error) {
	if s.providerRegistry == nil || hasSavedResponseID(*resolved.Responses) {
		return false, nil
	}

	route, lookupErr := s.providerRegistry.LookupRoute(resolved.Provider)
	if errors.Is(lookupErr, adapterprovider.ErrProviderNotRegistered) {
		return false, nil
	}

	if lookupErr != nil {
		return false, adapterErrInternal("select native provider", lookupErr)
	}

	if route.Dispatch == nil {
		return false, nil
	}

	backend, ok := route.Provider.(nativeResponsesProvider)
	if !ok {
		return false, nil
	}

	header := hctx.Request.Header
	native, standalone := backend.MatchNativeResponses(header, decoded)
	if !native || (len(req.Messages) == 0 && !standalone) {
		return false, nil
	}

	if failure := s.preflightChat(ctx, req, resolved, resolved.RequestID); failure != nil {
		return false, failure
	}

	rr := resolved.Responses
	request := adapterprovider.NativeRequest{
		Header:       header,
		Wire:         wire,
		Decoded:      decoded,
		Resolved:     resolved,
		DisableStore: s.savesResponses(rr) && rr.Store != nil && *rr.Store,
	}
	s.dispatchNativeResponses(ctx, hctx, backend, request, route.Dispatch.ProviderPath())

	return true, nil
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
	if !adapteropenai.ResponsesZstdEncoded(contentEncoding) {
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
		encodedBody, encoded := adapteropenai.EncodeResponsesBody(rewrittenBody, contentEncoding)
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

func (s *Server) dispatchNativeResponses(
	ctx context.Context,
	hctx *handlerCtx,
	backend nativeResponsesProvider,
	req adapterprovider.NativeRequest,
	path string,
) {
	resolved := req.Resolved
	request, writer := hctx.Request, hctx.Writer
	stream := resolved.Responses.Stream
	ctx, lifecycle := s.beginProviderRequestLifecycle(
		ctx,
		resolved,
		path,
		resolved.RequestID,
		resolved.Model,
		stream != nil && *stream,
	)
	var result adapterprovider.Result
	err := backend.ServeNativeResponses(
		ctx,
		req,
		func(exchange adapterprovider.NativeResponse) bool {
			if exchange.HTTP.StatusCode >= http.StatusMultipleChoices &&
				openAIIngressSurface(ctx) == adapterresolver.IngressCursor {
				snippet, readErr := io.ReadAll(
					io.LimitReader(exchange.HTTP.Body, passthroughModelLookupLimit),
				)
				if readErr != nil {
					s.log.WarnContext(
						ctx,
						"adapter.responses.error_body_read_failed",
						"err",
						readErr,
					)
				}

				failure := exchange.Failure(string(snippet))
				lifecycle.terminal(ctx, result, failure)
				s.respondAdapterError(writer, request, s.classifyProviderError(*resolved, failure))

				return false
			}

			return s.copyNativeResponses(ctx, writer, exchange, lifecycle, *resolved)
		},
	)
	if err != nil {
		lifecycle.terminal(ctx, result, err)
		s.respondAdapterError(writer, request, s.classifyProviderError(*resolved, err))
	}
}

func (s *Server) copyNativeResponses(
	ctx context.Context,
	writer http.ResponseWriter,
	exchange adapterprovider.NativeResponse,
	lifecycle *providerRequestLifecycle,
	resolved adapterresolver.ResolvedRequest,
) bool {
	response := exchange.HTTP
	if exchange.Stream {
		lifecycle.streamOpened(ctx)
	}

	success := response.StatusCode >= http.StatusOK &&
		response.StatusCode < http.StatusMultipleChoices
	storage := s.observeNativeResponse(writer, response, resolved, exchange.Stream, success)
	copied, err := s.copyObservedPassthroughResponse(
		ctx,
		writer,
		response,
		exchange.Stream,
		storage,
	)
	if storage != nil && storage.readBuffered(ctx, err == nil) == nil {
		s.persistNativeResponse(ctx, storage)
	}

	if err != nil {
		s.log.WarnContext(ctx, "adapter.responses.copy_failed", "err", err)
	} else if !success {
		err = exchange.Failure(strings.TrimSpace(string(copied.body)))
	}

	var result adapterprovider.Result
	lifecycle.terminal(ctx, result, err)

	return err == nil && success
}

func responsesSystemMessage(instructions string) ChatMessage {
	return ChatMessage{
		Role:             "system",
		Content:          json.RawMessage(strconv.Quote(instructions)),
		Name:             "",
		ToolCalls:        nil,
		FunctionCall:     nil,
		ToolCallID:       "",
		Reasoning:        "",
		ReasoningContent: "",
		Refusal:          "",
		Annotations:      nil,
		ReplayParts:      nil,
		Agent:            nil,
		SearchHistory:    nil,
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
		FunctionCall:     nil,
		ToolCallID:       "",
		Reasoning:        "",
		ReasoningContent: "",
		Refusal:          "",
		Annotations:      nil,
		ReplayParts:      nil,
		Agent:            nil,
		SearchHistory:    nil,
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

	prepared, prepareErr := s.prepareResponsesProvider(r, &resolvedReq)
	if prepareErr != nil {
		mappedErr := s.classifyProviderError(resolvedReq, prepareErr)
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
// writer. After the writer commits headers, errors use response.failed.
func (s *Server) dispatchResponsesStream(
	w http.ResponseWriter,
	r *http.Request,
	responseID string,
	alias string,
	resolvedReq adapterresolver.ResolvedRequest,
	prepared preparedResponsesProvider,
	warnings []adaptercompat.CompatibilityWarning,
) {
	ctx := r.Context()
	writer, err := newResponsesStreamWriter(w, responseID, alias, warnings, s.log)
	if err != nil {
		s.respondAdapterError(w, r, adapterErrInternal(err.Error(), err))
		return
	}

	writer.echo = responsesEcho(resolvedReq)
	writer.itemBase = responsesItemBase(responsesResponseID(resolvedReq.RequestID))
	writer.saveCompleted = s.responseSaver(ctx, resolvedReq)
	writer.requireUsageDetails = listenerFollowsDocumentedContract(ctx)
	writer.includeEncryptedReasoning = requestsEncryptedReasoning(resolvedReq)

	if !prepared.beginOnFirstEvent {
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
		prepared.path,
		resolvedReq.RequestID,
		resolvedReq.Model,
		true,
	)
	if writer.began {
		lifecycle.streamOpened(ctx)
	} else {
		writer.onBegin = func() { lifecycle.streamOpened(ctx) }
	}

	result, runErr := prepared.execute(ctx, writer, s)
	lifecycle.terminal(ctx, result, runErr)
	if runErr != nil {
		mappedErr := s.classifyProviderError(resolvedReq, runErr)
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

func requestsEncryptedReasoning(resolvedReq adapterresolver.ResolvedRequest) bool {
	return slices.Contains(resolvedReq.OpenAI.Include, "reasoning.encrypted_content")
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
	ctx := r.Context()
	collector := newProviderCollectorWriter()
	ctx, lifecycle := s.beginProviderRequestLifecycle(
		ctx,
		&resolvedReq,
		prepared.path,
		resolvedReq.RequestID,
		resolvedReq.Model,
		false,
	)
	result, runErr := prepared.execute(ctx, collector, s)
	lifecycle.terminal(ctx, result, runErr)
	if runErr != nil {
		mappedErr := s.classifyProviderError(resolvedReq, runErr)
		mappedErr.Warnings = warnings
		s.respondAdapterError(w, r, mappedErr)

		return
	}

	collected := adapterrender.CollectMessageWithNativePatchRepresentation(
		collector.events,
		resolvedReq.Cursor.NativePatchRepresentation(),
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
			err := adapterErrUpstreamFailed(
				prepared.path,
				"model provider omitted usage."+missing,
				nil,
			)
			s.respondAdapterError(w, r, err)

			return
		}
	}

	status, incompleteDetails := adapteropenai.ResponsesTerminalForFinishReason(result.FinishReason)
	itemResponseID := responsesResponseID(resolvedReq.RequestID)
	output := responsesOutputFromEventsWithOptions(
		itemResponseID,
		collector.events,
		status,
		requestsEncryptedReasoning(resolvedReq),
	)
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
		ItemIDBase: responsesItemBase(itemResponseID),
		Warnings:   warnings,
		Echo:       responsesEcho(resolvedReq),
	})
	resp.IncompleteDetails = incompleteDetails
	if save := s.responseSaver(ctx, resolvedReq); save != nil &&
		status == adapteropenai.ResponsesStatusCompleted {
		if err := save(&resp); err != nil {
			s.respondAdapterError(w, r, adapterErrInternal("save completed response", err))

			return
		}
	}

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
