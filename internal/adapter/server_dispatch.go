package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	adaptercodex "goodkind.io/clyde/internal/adapter/codex"
	adaptercompat "goodkind.io/clyde/internal/adapter/compat"
	"goodkind.io/clyde/internal/adapter/ingresscontract"
	adaptermodel "goodkind.io/clyde/internal/adapter/model"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/clydeingress"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/logevent"
	"goodkind.io/clyde/internal/slogger"
	"goodkind.io/gklog/correlation"
	"goodkind.io/gklog/trace"
)

func (s *Server) handleModels(ctx context.Context, hctx *handlerCtx) error {
	w := hctx.Writer
	r := hctx.Request
	if r.Method != http.MethodGet {
		return newAdapterError(adapterErrorMethodNotAllowed, "GET required")
	}

	corr := hctx.Correlation
	clydeingress.SetHTTPHeaders(corr, w.Header())
	registry := s.modelRegistry()
	entries := s.filterModelsForContext(ctx, registry.List())

	fingerprint := modelCatalogFingerprint(entries)
	if strings.TrimSpace(r.URL.Query().Get("client_version")) != "" {
		catalog := adaptercodex.BuildModelsCatalog(
			entries,
			adaptercodex.CapabilityMode{
				WebsocketEnabled: s.codexWebsocketEnabled(),
			},
		)
		catalogBody, err := json.Marshal(catalog)
		if err != nil {
			s.log.WarnContext(
				ctx,
				"adapter.models.codex_catalog_marshal_failed",
				"concern",
				"adapter.models.catalog",
				"err",
				err,
			)

			return fmt.Errorf("marshal codex models catalog: %w", err)
		}

		writeJSON(w, catalogBody)
		s.logModelsListed(ctx, r, corr, len(entries), fingerprint)

		return nil
	}

	resp := ModelsResponse{Object: "list", Data: nil}

	for _, m := range entries {
		resp.Data = append(resp.Data, s.advertisedModelEntry(registry, m))
	}

	respBody, err := json.Marshal(resp)
	if err != nil {
		s.log.WarnContext(
			ctx,
			"adapter.models.marshal_failed",
			"concern",
			"adapter.models.catalog",
			"err",
			err,
		)

		return fmt.Errorf("marshal models response: %w", err)
	}

	writeJSON(w, respBody)
	s.logModelsListed(ctx, r, corr, len(entries), fingerprint)

	return nil
}

func (s *Server) logModelsListed(
	ctx context.Context,
	r *http.Request,
	corr correlation.Context,
	modelCount int,
	fingerprint string,
) {
	attrs := []slog.Attr{
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.String("remote_addr", r.RemoteAddr),
		slog.String("user_agent", r.UserAgent()),
		slog.Int("model_count", modelCount),
		slog.String("catalog_fingerprint", fingerprint),
	}
	attrs = append(attrs, corr.Attrs()...)
	slogger.WithConcern(s.log, slogger.ConcernAdapterModelsCatalog).LogAttrs(
		ctx,
		slog.LevelInfo,
		"adapter.models.listed",
		append([]slog.Attr{slog.String("concern", "adapter.models.catalog")}, attrs...)...,
	)
}

func (s *Server) advertisedModelEntry(
	registry *Registry,
	m adaptermodel.ResolvedAlias,
) ModelEntry {
	entry := modelEntryFromResolved(m)
	if m.Backend == BackendCodex {
		entry = adaptercodex.ApplyCapabilityReport(
			entry,
			adaptercodex.CapabilityReportForModel(
				m,
				adaptercodex.CapabilityMode{
					WebsocketEnabled: s.codexWebsocketEnabled(),
				},
			),
		)
	}

	if m.Backend == BackendAnthropic {
		entry = applyModelContextLimit(
			entry,
			m.TransportLimits[config.AdapterModelTransportAnthropic],
		)
	}

	entry.Created = registry.LoadedUnix()

	return entry
}

// handleModel returns an advertised model or a model that a route rule
// resolves for the ingress surface. For a fallback-only model, handleModel
// requests its metadata from the OpenAI-compatible upstream. Any other
// identifier returns the documented model_not_found error.
func (s *Server) handleModel(ctx context.Context, hctx *handlerCtx) error {
	w := hctx.Writer
	r := hctx.Request
	if r.Method != http.MethodGet {
		return newAdapterError(adapterErrorMethodNotAllowed, "GET required")
	}

	clydeingress.SetHTTPHeaders(hctx.Correlation, w.Header())
	requestedModel := strings.TrimSpace(r.PathValue("model"))
	registry := s.modelRegistry()
	entry, found := s.lookupModelEntry(ctx, registry, requestedModel)
	if !found {
		if fallback, ok := fallbackOnlyModel(ctx, registry, requestedModel); ok &&
			s.allowsProvider(ctx, fallback.Backend) {
			return s.forwardPassthroughModel(ctx, w, fallback, requestedModel)
		}

		return adapterErrModelNotFound("The model '" + requestedModel + "' does not exist")
	}

	body, err := json.Marshal(entry)
	if err != nil {
		s.log.WarnContext(
			ctx,
			"adapter.models.retrieve_marshal_failed",
			"concern",
			"adapter.models.catalog",
			"err",
			err,
		)

		return fmt.Errorf("marshal model response: %w", err)
	}

	writeJSON(w, body)

	return nil
}

func fallbackOnlyModel(
	ctx context.Context,
	registry *Registry,
	requestedModel string,
) (adaptermodel.ResolvedAlias, bool) {
	var none adaptermodel.ResolvedAlias
	if requestedModel == "" {
		return none, false
	}

	resolved, _, err := registry.Resolve(openAIIngressSurface(ctx), requestedModel, "")
	if err != nil || resolved.Backend != adaptermodel.BackendPassthroughOverride {
		return none, false
	}

	return resolved, true
}

// lookupModelEntry returns false for a fallback-only model. handleModel
// requests that model from the OpenAI-compatible upstream.
func (s *Server) lookupModelEntry(
	ctx context.Context,
	registry *Registry,
	requestedModel string,
) (ModelEntry, bool) {
	var notFound ModelEntry
	if requestedModel == "" {
		return notFound, false
	}

	for _, m := range s.filterModelsForContext(ctx, registry.List()) {
		if m.Alias == requestedModel {
			return s.advertisedModelEntry(registry, m), true
		}
	}

	resolved, _, err := registry.Resolve(openAIIngressSurface(ctx), requestedModel, "")
	if err != nil || resolved.Backend == adaptermodel.BackendPassthroughOverride ||
		!s.allowsProvider(ctx, resolved.Backend) {
		return notFound, false
	}

	entry := s.advertisedModelEntry(registry, resolved)
	entry.ID = requestedModel

	return entry, true
}

func modelEntryFromResolved(m adaptermodel.ResolvedAlias) ModelEntry {
	advertised := m.Context

	return ModelEntry{
		ID:                               m.Alias,
		Object:                           "model",
		Created:                          0,
		OwnedBy:                          "clyde",
		Context:                          advertised,
		ContextWindow:                    advertised,
		ContextLength:                    advertised,
		MaxContextLength:                 advertised,
		MaxContextTokens:                 advertised,
		MaxModelLen:                      advertised,
		MaxTokens:                        advertised,
		InputTokenLimit:                  advertised,
		MaxInputTokens:                   advertised,
		ContextTokenLimit:                advertised,
		ContextTokenLimitCamel:           advertised,
		ContextTokenLimitForMaxMode:      advertised,
		ContextTokenLimitForMaxModeCamel: advertised,
		Efforts:                          m.Efforts,
		Backend:                          m.Backend.String(),
		ClaudeModel:                      m.WireModel,
	}
}

func applyModelContextLimit(entry ModelEntry, limit int) ModelEntry {
	if limit <= 0 {
		return entry
	}

	entry.Context = limit
	entry.ContextWindow = limit
	entry.ContextLength = limit
	entry.MaxContextLength = limit
	entry.MaxContextTokens = limit
	entry.MaxModelLen = limit
	entry.MaxTokens = limit
	entry.InputTokenLimit = limit
	entry.MaxInputTokens = limit
	entry.ContextTokenLimit = limit
	entry.ContextTokenLimitCamel = limit
	entry.ContextTokenLimitForMaxMode = limit
	entry.ContextTokenLimitForMaxModeCamel = limit

	return entry
}

func requestBodyReader(writer http.ResponseWriter, body io.ReadCloser, limit int64) io.Reader {
	if limit == 0 {
		return body
	}

	return http.MaxBytesReader(writer, body, limit)
}

func readRequestBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if limit > 0 && r.ContentLength > limit {
		return nil, requestBodyTooLarge(limit)
	}

	body, err := io.ReadAll(requestBodyReader(w, r.Body, limit))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, requestBodyTooLarge(limit)
		}

		return nil, adapterErrInvalidRequest("failed to read body", err)
	}

	return body, nil
}

func requestBodyTooLarge(limit int64) *adapterError {
	size := fmt.Sprintf("%d bytes", limit)
	const mib = 1 << 20
	if limit%mib == 0 {
		size += fmt.Sprintf(" (%d MiB)", limit/mib)
	}

	failure := adapterErrInvalidRequest(
		"Request body exceeds the maximum size of "+size+".",
		&http.MaxBytesError{Limit: limit},
	)
	failure.Param = "body"

	return failure
}

func (s *Server) handleChat(ctx context.Context, hctx *handlerCtx) (err error) {
	defer trace.Op(ctx, "adapter.openai.chat_completions")(&err)
	started := clock.Now()
	w := hctx.Writer
	r := hctx.Request
	if r.Method != http.MethodPost {
		return newAdapterError(adapterErrorMethodNotAllowed, "POST required")
	}

	corr := hctx.Correlation
	reqID := corr.RequestID
	clydeingress.SetHTTPHeaders(corr, w.Header())
	body, err := readRequestBody(w, r, s.chatRequestBodyLimit(r.URL.Path))
	if err != nil {
		return err
	}

	ingress := s.ingress
	if ingress == nil {
		return adapterErrInternal("ingress contract not registered", nil)
	}

	if capW := s.beginIngressCapture(hctx); capW != nil {
		w = hctx.Writer
		defer func() {
			s.finishIngressCapture(capW, hctx.Correlation, r, body, started, err)
		}()
	}

	ctx, r, corr, recorder := s.recordChatIngress(ctx, r, corr, ingress)
	defer s.completeChatLogRecorder(ctx, recorder)
	discovery := DiscoverRequest(body)

	req, err := s.prepareChatRequest(ctx, corr, reqID, body, len(body), recorder)
	if err != nil {
		return err
	}

	ctx, r, corr, ingressCtx, bodyFacets := s.applyBodyChatIdentity(
		ctx,
		r,
		corr,
		recorder,
		ingress,
		&req,
	)
	// The ingress capture defer reads hctx.Correlation when it runs, after the
	// response completes. Publishing the body-derived chat identity here is what
	// lets the captured row carry the conversation it belongs to; the header-only
	// correlation built at handler construction does not have it yet.
	hctx.Correlation = corr

	ctx, err = s.prepareReplyReplay(ctx, r, ingress, ingressCtx, &req)
	if err != nil {
		return err
	}

	r = r.WithContext(ctx)

	// The resolver is the authoritative single resolution path. It maps
	// the alias and reasoning effort to a typed ResolvedRequest carrying
	// provider identity, effort, budget, and the per-provider knobs the
	// dispatcher and backends consume directly.
	resolvedReq, resolverErr := s.resolveChatForDispatch(
		ctx,
		corr,
		req,
		ingress,
		ingressCtx,
		recorder,
		bodyFacets,
	)
	if resolverErr != nil {
		return resolverErr
	}

	effort := resolvedReq.Effort.String()

	if err := s.validateAndPrepareChatDispatch(
		ctx,
		r,
		recorder,
		body,
		&req,
		discovery,
		&resolvedReq,
		reqID,
	); err != nil {
		return err
	}

	s.logChatReceived(ctx, corr, reqID, req, ingressCtx, ingress, &resolvedReq, chatToolNames(req))
	if ingressCtx.PathKind == ingresscontract.PathKindSubagent && ingressCtx.GenerationID == "" {
		s.logSubagentMissingGenerationID(ctx, r, corr, reqID, ingressCtx, ingress, discovery)
	}

	if perr := s.preflightChat(ctx, &req, &resolvedReq, reqID); perr != nil {
		recorder.EmitError(ctx, "preflight_failed", perr.Error())
		return perr
	}

	s.emitChatProviderSendStartedLeg(ctx, recorder, corr, req, &resolvedReq, effort, bodyFacets)
	s.dispatchResolvedChat(w, r, req, effort, reqID, body, ingressCtx, resolvedReq)
	s.completeChatDispatchLegs(ctx, recorder, corr, req, &resolvedReq, effort, bodyFacets)

	return nil
}

func (s *Server) validateAndPrepareChatDispatch(
	ctx context.Context,
	r *http.Request,
	recorder *logevent.Recorder,
	body []byte,
	req *ChatRequest,
	discovery RequestDiscovery,
	resolved *adapterresolver.ResolvedRequest,
	reqID string,
) error {
	if err := s.applyBackendOverride(r, *req, resolved, reqID); err != nil {
		recorder.EmitError(ctx, "backend_override_failed", err.Error())
		return err
	}

	if providerErr := s.ensureProviderAllowed(ctx, resolved.Provider); providerErr != nil {
		recorder.EmitError(ctx, "provider_not_exposed", providerErr.Error())
		return providerErr
	}

	return prepareDocumentedChat(ctx, recorder, body, req, discovery, resolved)
}

func prepareDocumentedChat(
	ctx context.Context,
	recorder *logevent.Recorder,
	body []byte,
	req *ChatRequest,
	discovery RequestDiscovery,
	resolved *adapterresolver.ResolvedRequest,
) error {
	if err := rejectUndocumentedChatFields(
		ctx,
		recorder,
		body,
		*req,
		discovery,
		resolved,
	); err != nil {
		return err
	}

	return prepareCodexChatFormat(req, resolved)
}

func prepareCodexChatFormat(
	req *ChatRequest,
	resolved *adapterresolver.ResolvedRequest,
) error {
	if resolved.Provider != BackendCodex {
		return nil
	}

	text, err := adapteropenai.MarshalResponsesTextForChatFormat(req.ResponseFormat)
	if err != nil {
		return adapterErrInvalidRequest(err.Error(), err)
	}

	if len(text) == 0 {
		return nil
	}

	req.Text = text
	req.ResponseFormat = nil
	resolved.OpenAI.Text = text
	resolved.OpenAI.ResponseFormat = nil

	return nil
}

func rejectUndocumentedChatFields(
	ctx context.Context,
	recorder *logevent.Recorder,
	body []byte,
	req ChatRequest,
	discovery RequestDiscovery,
	resolvedReq *adapterresolver.ResolvedRequest,
) error {
	if !listenerFollowsDocumentedContract(ctx) {
		return nil
	}

	rejectErr := documentedChatRejection(body, req, discovery, resolvedReq)
	if rejectErr == nil {
		return nil
	}

	recorder.EmitError(ctx, "unsupported_parameter", rejectErr.Error())

	return rejectErr
}

// handleChat runs documentedChatRejection on the generic OpenAI listener
// before any provider request starts.
func documentedChatRejection(
	body []byte,
	req ChatRequest,
	discovery RequestDiscovery,
	resolvedReq *adapterresolver.ResolvedRequest,
) *adapterError {
	fields, err := adapteropenai.DecodeFieldSet(body)
	if err != nil {
		return adapterErrInvalidJSON("invalid JSON: "+err.Error(), err)
	}

	var n *int
	if req.N != 0 {
		n = &req.N
	}

	values := adaptercompat.ChatRequestValues{
		Stream:                   req.Stream,
		Temperature:              req.Temperature,
		TopP:                     req.TopP,
		PresencePenalty:          req.PresencePenalty,
		FrequencyPenalty:         req.FrequencyPenalty,
		N:                        n,
		Logprobs:                 req.Logprobs,
		TopLogprobs:              req.TopLogprobs,
		Store:                    req.Store,
		ServiceTier:              req.ServiceTier,
		ToolChoice:               req.ToolChoice,
		FunctionCall:             req.FunctionCall,
		Modalities:               req.Modalities,
		ResponseFormat:           req.ResponseFormat,
		AllowCodexResponseFormat: true,
		UnknownKeys:              discovery.UnknownKeys,
	}
	presenceFor := func(param string) int { return int(fields.Presence(param)) }
	rejection, rejected := adaptercompat.ChatRejection(presenceFor, values, resolvedReq.Provider)
	if !rejected {
		return nil
	}

	return adapterErrRejectedParameter(rejection)
}

func openAIIngressSurface(ctx context.Context) adapterresolver.IngressSurface {
	if ingressLabelFromContext(ctx) == string(adapterresolver.IngressCursor) {
		return adapterresolver.IngressCursor
	}

	return adapterresolver.IngressOpenAI
}

// listenerFollowsDocumentedContract returns true only for the "openai"
// label. [Server.StartOnListeners] labels each accepted connection "openai"
// or "cursor". An unlabeled in-process request uses the compatibility
// behavior.
func listenerFollowsDocumentedContract(ctx context.Context) bool {
	return ingressLabelFromContext(ctx) == string(adapterresolver.IngressOpenAI)
}

func applyHeaderIngressContext(
	ctx context.Context,
	r *http.Request,
	corr correlation.Context,
	ingress ingresscontract.IngressContract,
) (context.Context, *http.Request, correlation.Context, []logevent.Facet) {
	headerIngressCtx := ingress.TranslateHeaders(r.Header)
	if headerIngressCtx.ConversationID != "" && clydeingress.ChatKey(corr) == "" {
		corr = clydeingress.WithChatIdentity(
			corr,
			headerIngressCtx.ConversationID,
			"native",
			headerIngressCtx.ConversationID,
			"",
		)
	}

	corr = corr.WithIdentityAttributes(ingress.CorrelationAttrs(headerIngressCtx)...)
	ctx = correlation.WithContext(ctx, corr)

	return ctx, r.WithContext(ctx), corr, ingress.RequestFacets(headerIngressCtx)
}

// applyBodyChatIdentity folds the body-derived ingress translation, chat
// identity resolution, and correlation enrichment into ctx, r, and corr. It
// normalizes req.Model, emits the client-metadata leg, and returns the
// translated ingress context and body facets the dispatch path consumes.
func (s *Server) applyBodyChatIdentity(
	ctx context.Context,
	r *http.Request,
	corr correlation.Context,
	recorder *logevent.Recorder,
	ingress ingresscontract.IngressContract,
	req *ChatRequest,
) (
	context.Context,
	*http.Request,
	correlation.Context,
	ingresscontract.IngressContext,
	[]logevent.Facet,
) {
	ingressCtx := ingress.Translate(ingresscontract.ChatRequestPrimitive{Body: *req})
	corr = corr.WithIdentityAttributes(ingress.CorrelationAttrs(ingressCtx)...)
	identity := ingress.ResolveIdentity(
		corr,
		ingressCtx,
		ingresscontract.ChatRequestPrimitive{Body: *req},
	)
	// Body-derived backfill must not overwrite a header-resolved ChatKey.
	// WithChatKey is a first-wins setter; only the source/root/branch fields
	// get rewritten as a unit when the body has the canonical identity.
	corr = clydeingress.WithChatKey(corr, identity.ChatKey)
	if identity.ChatKeySource != "" || identity.ChatRootKey != "" || identity.ChatBranchKey != "" {
		corr = clydeingress.WithChatIdentity(
			corr,
			clydeingress.ChatKey(corr),
			identity.ChatKeySource,
			identity.ChatRootKey,
			identity.ChatBranchKey,
		)
	}

	ctx = correlation.WithContext(ctx, corr)
	r = r.WithContext(ctx)
	bodyFacets := ingress.RequestFacets(ingressCtx)
	s.emitChatClientMetadataLeg(ctx, recorder, corr, bodyFacets)
	req.Model = ingressCtx.NormalizedModel
	s.logChatForkDetected(ctx, corr, identity)

	return ctx, r, corr, ingressCtx, bodyFacets
}

func (s *Server) prepareChatRequest(
	ctx context.Context,
	corr correlation.Context,
	reqID string,
	body []byte,
	bodyBytes int,
	recorder *logevent.Recorder,
) (ChatRequest, error) {
	var req ChatRequest
	var parseErr error
	family := ingresscontract.IngressFamily(ingressLabelFromContext(ctx))
	if ingress, ok := defaultIngressRegistry.contract(family); ok {
		parseErr = json.Unmarshal(body, ingress.ChatRequestUnmarshaller(&req))
	} else {
		parseErr = json.Unmarshal(body, &req)
	}

	s.emitChatPayloadLeg(ctx, recorder, body, parseErr)
	if parseErr != nil {
		recorder.EmitError(ctx, "invalid_json", parseErr.Error())
		s.logChatParseFailed(ctx, corr, reqID, bodyBytes, parseErr)

		return ChatRequest{}, adapterErrInvalidJSON("invalid JSON: "+parseErr.Error(), parseErr)
	}

	if !listenerFollowsDocumentedContract(ctx) {
		forceStreamUsageOptIn(&req)
	}

	if normErr := normalizeRequestMessages(&req); normErr != nil {
		recorder.EmitError(ctx, "message_normalization_failed", normErr.Error())
		return ChatRequest{}, normErr
	}

	if len(req.Messages) == 0 {
		s.logMessagesRequired(ctx, corr, reqID, req)
		recorder.EmitError(ctx, "messages_required", "messages is required")

		return ChatRequest{}, adapterErrInvalidRequest("messages is required", nil)
	}

	return req, nil
}

// logChatParseFailed records a body that did not parse as JSON.
func (s *Server) logChatParseFailed(
	ctx context.Context,
	corr correlation.Context,
	reqID string,
	bodyBytes int,
	parseErr error,
) {
	slogger.WithConcern(s.log, slogger.ConcernAdapterHTTPErrors).LogAttrs(
		ctx,
		slog.LevelWarn,
		"adapter.chat.parse_failed",
		append(
			[]slog.Attr{slog.String("concern", "adapter.http.errors")},
			correlation.AppendAttrs(
				[]slog.Attr{
					slog.String("request_id", reqID),
					slog.String("err", parseErr.Error()),
					slog.Int("body_bytes", bodyBytes),
				},
				corr,
			)...,
		)...,
	)
}

// normalizeRequestMessages folds Responses-style input into req.Messages.
// Returns a non-nil adapter error when the caller should abort.
func normalizeRequestMessages(req *ChatRequest) error {
	if len(req.Messages) != 0 || len(req.Input) == 0 {
		return nil
	}

	if _, err := parseMessagesFromInput(req); err != nil {
		return adapterErrInvalidRequest(err.Error(), err)
	}

	return nil
}

// logMessagesRequired records a request that arrived with no messages.
func (s *Server) logMessagesRequired(
	ctx context.Context,
	corr correlation.Context,
	reqID string,
	req ChatRequest,
) {
	slogger.WithConcern(s.log, slogger.ConcernAdapterChatPreflight).LogAttrs(
		ctx,
		slog.LevelWarn,
		"adapter.chat.validation_failed",
		append(
			[]slog.Attr{slog.String("concern", "adapter.chat.preflight")},
			correlation.AppendAttrs(
				[]slog.Attr{
					slog.String("request_id", reqID),
					slog.String("model", req.Model),
					slog.String("reason", "messages_required"),
				},
				corr,
			)...,
		)...,
	)
}

// chatToolNames flattens tool and legacy function names from a chat request.
func chatToolNames(req ChatRequest) []string {
	toolNames := make([]string, 0, len(req.Tools))
	for _, t := range req.Tools {
		toolNames = append(toolNames, t.Function.Name)
	}

	for _, f := range req.Functions {
		toolNames = append(toolNames, f.Name)
	}

	return toolNames
}

func parseMessagesFromInput(req *ChatRequest) (int, error) {
	var inputItems []adapteropenai.ResponsesInputMessage
	if err := json.Unmarshal(req.Input, &inputItems); err != nil {
		slog.Warn(
			"adapter.server_dispatch.input_payload_invalid",
			"concern",
			"adapter.chat.dispatch",
			"err",
			err,
		)

		return 0, fmt.Errorf("invalid input payload: %w", err)
	}

	if len(inputItems) == 0 {
		return 0, nil
	}

	messages := make([]ChatMessage, 0, len(inputItems))
	for _, item := range inputItems {
		var err error
		messages, err = appendInputMessage(messages, item)
		if err != nil {
			return 0, err
		}
	}

	if len(messages) != 0 {
		req.Messages = messages
	}

	return len(messages), nil
}

func appendInputMessage(
	messages []ChatMessage,
	item adapteropenai.ResponsesInputMessage,
) ([]ChatMessage, error) {
	if item.Type == adapteropenai.ResponsesInputTypeAdditionalTools {
		return messages, nil
	}

	if message, ok := item.ToolMessage(); ok {
		messages = append(messages, message)

		return messages, nil
	}

	if message, ok := item.ReasoningMessage(); ok {
		messages = append(messages, message)

		return messages, nil
	}

	role := strings.TrimSpace(item.Role)
	if role == "" {
		return messages, nil
	}

	content, err := parseInputContent(item.Content)
	if err != nil {
		return nil, err
	}

	messages = append(
		messages,
		ChatMessage{
			Role:             role,
			Content:          content,
			Name:             "",
			ToolCalls:        nil,
			ToolCallID:       "",
			Reasoning:        "",
			ReasoningContent: "",
			Refusal:          "",
			Annotations:      nil,
			ReplayParts:      nil,
		},
	)

	return messages, nil
}

type responsesInputContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL json.RawMessage `json:"image_url,omitempty"`
}

type openAIChatContentPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL json.RawMessage `json:"image_url,omitempty"`
}

type imageURLObject struct {
	URL string `json:"url"`
}

func parseInputContent(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return json.RawMessage(`""`), nil
	}

	switch trimmed[0] {
	case '"':
		// The input item already owns the decoded JSON bytes.
		return trimmed, nil
	case '{':
		var part responsesInputContentPart
		if err := json.Unmarshal(raw, &part); err != nil {
			slog.Warn(
				"adapter.server_dispatch.input_content_invalid",
				"concern",
				"adapter.chat.dispatch",
				"shape",
				"object",
				"err",
				err,
			)

			return nil, fmt.Errorf("invalid input content: %w", err)
		}

		return parseInputParts([]responsesInputContentPart{part})
	case '[':
		var parts []responsesInputContentPart
		if err := json.Unmarshal(raw, &parts); err != nil {
			return nil, fmt.Errorf("invalid input content: %w", err)
		}

		return parseInputParts(parts)
	default:
		return nil, fmt.Errorf("invalid input content type")
	}
}

// responsesInputPartType enumerates the OpenAI Responses-API input
// content-part type strings the adapter normalizes into the OpenAI
// chat-completion content-part shape.
type responsesInputPartType string

const (
	responsesInputPartText       responsesInputPartType = "text"
	responsesInputPartInputText  responsesInputPartType = "input_text"
	responsesInputPartOutputText responsesInputPartType = "output_text"
	responsesInputPartImageURL   responsesInputPartType = "image_url"
	responsesInputPartInputImage responsesInputPartType = "input_image"
)

func parseInputParts(parts []responsesInputContentPart) (json.RawMessage, error) {
	out := make([]openAIChatContentPart, 0, len(parts))
	for _, p := range parts {
		switch responsesInputPartType(p.Type) {
		case responsesInputPartText, responsesInputPartInputText, responsesInputPartOutputText:
			out = append(
				out,
				openAIChatContentPart{
					Type:     "text",
					Text:     p.Text,
					ImageURL: nil,
				},
			)
		case responsesInputPartImageURL:
			if len(p.ImageURL) == 0 {
				continue
			}

			out = append(
				out,
				openAIChatContentPart{
					Type:     "image_url",
					Text:     "",
					ImageURL: p.ImageURL,
				},
			)
		case responsesInputPartInputImage:
			image, ok := normalizeResponsesInputImageURL(p.ImageURL)
			if !ok {
				continue
			}

			out = append(
				out,
				openAIChatContentPart{
					Type:     "image_url",
					Text:     "",
					ImageURL: image,
				},
			)
		}
	}

	if len(out) == 0 {
		return json.RawMessage(`""`), nil
	}

	buf, err := json.Marshal(out)
	if err != nil {
		slog.Warn(
			"adapter.server_dispatch.input_content_marshal_failed",
			"concern",
			"adapter.chat.dispatch",
			"err",
			err,
		)

		return nil, fmt.Errorf("failed to normalize input content: %w", err)
	}

	return buf, nil
}

func normalizeResponsesInputImageURL(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, false
	}

	if trimmed[0] == '{' {
		return json.RawMessage(trimmed), true
	}

	if trimmed[0] != '"' {
		return nil, false
	}

	var imageURL string
	if err := json.Unmarshal(raw, &imageURL); err != nil {
		return nil, false
	}

	encoded, err := json.Marshal(imageURLObject{URL: imageURL})
	if err != nil {
		return nil, false
	}

	return encoded, true
}

func forceStreamUsageOptIn(req *ChatRequest) {
	if req == nil {
		return
	}

	if req.StreamOptions == nil {
		req.StreamOptions = &StreamOptions{IncludeUsage: true}
		return
	}

	req.StreamOptions.IncludeUsage = true
}
