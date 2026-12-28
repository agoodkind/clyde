package adapter

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"goodkind.io/clyde/internal/adapter/ingresscontract"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/logevent"
	"goodkind.io/clyde/internal/slogger"
	"goodkind.io/gklog/correlation"
)

// This file holds every dispatch-time logging helper that consumes a
// vendor IngressContract or IngressContext. Keeping these in one
// place makes the ingress boundary visible: anything that needs
// vendor-typed log attributes goes through ingress.LogAttrs in this
// file, and the rest of the dispatcher in server_dispatch.go speaks
// only ChatRequest, ResolvedAlias, and the typed adapter types.

func (s *Server) recordChatIngress(
	ctx context.Context,
	request *http.Request,
	corr correlation.Context,
	ingress ingresscontract.IngressContract,
) (context.Context, *http.Request, correlation.Context, *logevent.Recorder) {
	ctx, request, corr, facets := applyHeaderIngressContext(ctx, request, corr, ingress)
	recorder := s.beginChatLogRecorder(request, corr)
	s.emitChatRequestLeg(
		ctx,
		recorder,
		logevent.LegAdapterIngress,
		logevent.PhaseStarted,
		logevent.StatusOK,
		facets,
	)

	return ctx, request, corr, recorder
}

func (s *Server) resolveChatForDispatch(
	ctx context.Context,
	corr correlation.Context,
	req ChatRequest,
	ingress ingresscontract.IngressContract,
	ingressCtx ingresscontract.IngressContext,
	recorder *logevent.Recorder,
	bodyFacets []logevent.Facet,
) (adapterresolver.ResolvedRequest, error) {
	resolved, err := resolveCursorChatRequest(
		openAIIngressSurface(ctx),
		req,
		adapterresolver.NewModelRegistryAdapter(s.modelRegistry()),
	)
	if err == nil {
		resolved.RequestID = corr.RequestID
		resolved.Correlation = corr
		effort := resolved.Effort.String()
		s.logChatResolved(ctx, corr, corr.RequestID, req, ingressCtx, ingress, &resolved, effort)
		s.emitChatModelResolveLeg(ctx, recorder, corr, &resolved, effort, bodyFacets)
		s.logResolverOutcome(ctx, corr, corr.RequestID, req, ingressCtx, &resolved, nil)
		applyReplayIdentity(ctx, &resolved)

		return resolved, nil
	}

	s.logChatResolveFailed(ctx, corr, corr.RequestID, req, ingressCtx, ingress, err)
	recorder.EmitError(ctx, "model_resolve_failed", err.Error())
	if invalidRequest, isInvalid := errors.AsType[*adapterresolver.InvalidRequestError](
		err,
	); isInvalid {
		return resolved, adapterErrInvalidRequest(invalidRequest.Error(), err)
	}

	return resolved, adapterErrModelNotFound(err.Error())
}

// logChatResolveFailed records a model lookup failure with vendor
// ingress context. Vendor-specific log attrs come back through the
// registered IngressContract so the dispatcher carries no Cursor type.
func (s *Server) logChatResolveFailed(
	ctx context.Context,
	corr correlation.Context,
	reqID string,
	req ChatRequest,
	ingressCtx ingresscontract.IngressContext,
	ingress ingresscontract.IngressContract,
	err error,
) {
	attrs := []slog.Attr{
		slog.String("request_id", reqID),
		slog.String("model", req.Model),
		slog.String("err", err.Error()),
	}
	attrs = append(attrs, ingress.LogAttrs(ingressCtx, req.Model, nil)...)
	attrs = append(attrs, corr.Attrs()...)
	slogger.WithConcern(s.log, slogger.ConcernAdapterModelsResolve).LogAttrs(
		ctx,
		slog.LevelWarn,
		"adapter.model.resolve_failed",
		append(
			[]slog.Attr{
				slog.String(
					"concern",

					// logChatResolved records the successful resolution of a chat alias.
					"adapter.models.resolve",
				),
			},
			attrs...,
		)...,
	)
}

func (s *Server) logChatResolved(
	ctx context.Context,
	corr correlation.Context,
	reqID string,
	req ChatRequest,
	ingressCtx ingresscontract.IngressContext,
	ingress ingresscontract.IngressContract,
	resolved *adapterresolver.ResolvedRequest,
	effort string,
) {
	resolveAttrs := []slog.Attr{
		slog.String("request_id", reqID),
		slog.String("alias", req.Model),
		slog.String("backend", resolvedRequestBackendName(resolved)),
		slog.String("resolved_model", resolvedModelString(resolved)),
		slog.String("effort", effort),
		slog.Int("context_window", resolvedContextWindow(resolved)),
		slog.Bool("stream", req.Stream),
	}
	resolveAttrs = append(resolveAttrs, ingress.LogAttrs(ingressCtx, req.Model, nil)...)
	resolveAttrs = append(resolveAttrs, corr.Attrs()...)
	slogger.WithConcern(s.log, slogger.ConcernAdapterModelsResolve).LogAttrs(
		ctx,
		slog.LevelDebug,
		"adapter.model.resolved",
		append(
			[]slog.Attr{
				slog.String(
					"concern",

					// logResolverOutcome emits the typed-resolver shadow event and stamps
					// request id and correlation onto the resolved request when it succeeded.
					"adapter.models.resolve",
				),
			},
			resolveAttrs...,
		)...,
	)
}

func (s *Server) logResolverOutcome(
	ctx context.Context,
	corr correlation.Context,
	reqID string,
	req ChatRequest,
	ingressCtx ingresscontract.IngressContext,
	resolvedReq *adapterresolver.ResolvedRequest,
	resolverErr error,
) {
	if resolverErr != nil {
		slogger.WithConcern(s.log, slogger.ConcernAdapterModelsResolve).LogAttrs(
			ctx,
			slog.LevelDebug,
			"adapter.resolver.unresolved",
			slog.String("concern", "adapter.models.resolve"),
			slog.String("request_id", reqID),
			slog.String("alias", req.Model),
			slog.String("err", resolverErr.Error()),
		)

		return
	}

	resolvedReq.RequestID = reqID
	resolvedReq.Correlation = corr
	resolverAttrs := []slog.Attr{
		slog.String("request_id", reqID),
		slog.String("alias", req.Model),
		slog.String("provider", resolvedReq.Provider.String()),
		slog.String("family", resolvedReq.Family),
		slog.String("model", resolvedReq.Model),
		slog.String("effort", resolvedReq.Effort.String()),
		slog.Int("input_tokens_budget", resolvedReq.ContextBudget.InputTokens),
		slog.Int("output_tokens_budget", resolvedReq.ContextBudget.OutputTokens),
		slog.String("conversation_id", ingressCtx.ConversationID),
		slog.Bool("subagent_tool_available", ingressCtx.HasSubagentTool),
		slog.Bool("has_create_plan_tool", ingressCtx.HasCreatePlanTool),
		slog.Bool("has_apply_patch_tool", ingressCtx.HasApplyPatchTool),
		slog.Int("mcp_tool_count", len(ingressCtx.MCPToolNames)),
	}
	resolverAttrs = append(resolverAttrs, corr.Attrs()...)
	slogger.WithConcern(s.log, slogger.ConcernAdapterModelsResolve).LogAttrs(
		ctx,
		slog.LevelDebug,
		"adapter.resolver.resolved",
		append([]slog.Attr{slog.String("concern", "adapter.models.resolve")}, resolverAttrs...)...,
	)
}

// logChatReceived records the dispatch-time view of a chat request.
func (s *Server) logChatReceived(
	ctx context.Context,
	corr correlation.Context,
	reqID string,
	req ChatRequest,
	ingressCtx ingresscontract.IngressContext,
	ingress ingresscontract.IngressContract,
	resolved *adapterresolver.ResolvedRequest,
	toolNames []string,
) {
	attrs := []slog.Attr{
		slog.String("request_id", reqID),
		slog.String("alias", req.Model),
		slog.String("model", resolvedModelString(resolved)),
		slog.String("backend", resolvedRequestBackendName(resolved)),
		slog.Int("message_count", len(req.Messages)),
		slog.Int("tool_count", len(req.Tools)+len(req.Functions)),
		slog.Any("tool_names", toolNames),
		slog.Bool("stream", req.Stream),
	}
	attrs = append(attrs, ingress.LogAttrs(ingressCtx, req.Model, toolNames)...)
	attrs = appendFacetSlogAttrs(attrs, ingress.RequestFacets(ingressCtx))
	attrs = append(attrs, corr.Attrs()...)
	slogger.WithConcern(s.log, slogger.ConcernAdapterChatDispatch).LogAttrs(
		ctx,
		slog.LevelDebug,
		"adapter.chat.received",
		append(
			[]slog.Attr{
				slog.String(
					"concern",

					// logSubagentMissingGenerationID flags a vendor subagent request that
					// arrived without the expected generation_id metadata.
					"adapter.chat.dispatch",
				),
			},
			attrs...,
		)...,
	)
}

func (s *Server) logSubagentMissingGenerationID(
	ctx context.Context,
	r *http.Request,
	corr correlation.Context,
	reqID string,
	ingressCtx ingresscontract.IngressContext,
	ingress ingresscontract.IngressContract,
	discovery RequestDiscovery,
) {
	missingAttrs := []slog.Attr{
		slog.String("request_id", reqID),
		slog.Bool("subagent_tool_available", ingressCtx.HasSubagentTool),
		slog.Any("metadata_keys", discovery.MetadataKeys),
		slog.Any("header_names", HeaderNames(r.Header)),
	}
	missingAttrs = append(
		missingAttrs,
		ingress.LogAttrs(ingressCtx, "", ingressCtx.RawToolNames)...,
	)
	missingAttrs = append(missingAttrs, corr.Attrs()...)
	slogger.WithConcern(s.log, slogger.ConcernAdapterModelsCursor).LogAttrs(
		ctx,
		slog.LevelInfo,
		"adapter.cursor.generation_id_missing",
		append(
			[]slog.Attr{
				slog.String(
					"concern",

					// logChatForkDetected records the per-daemon branch fork event when
					// the registered IngressContract reports one for this request.
					"adapter.models.cursor",
				),
			},
			missingAttrs...,
		)...,
	)
}

// resolvedModelString returns the resolved wire model id, empty-safe.
func resolvedModelString(resolved *adapterresolver.ResolvedRequest) string {
	if resolved == nil {
		return ""
	}

	return resolved.Model
}

// resolvedContextWindow returns the resolved input-token budget,
// empty-safe.
func resolvedContextWindow(resolved *adapterresolver.ResolvedRequest) int {
	if resolved == nil {
		return 0
	}

	return resolved.ContextBudget.InputTokens
}

func (s *Server) logChatForkDetected(
	ctx context.Context,
	corr correlation.Context,
	identity ingresscontract.ChatIdentityPrimitive,
) {
	if !identity.Fork.Detected {
		return
	}

	attrs := []slog.Attr{
		slog.String("chat_root_key", identity.ChatRootKey),
		slog.String("chat_branch_key", identity.ChatBranchKey),
		slog.String("prior_branch_key", identity.Fork.PriorBranchKey),
		slog.Int("message_count", identity.MessageCount),
		slog.Int("tool_count", identity.ToolCount),
		slog.Int("common_prefix_len", identity.Fork.CommonPrefixLen),
	}
	attrs = append(attrs, corr.Attrs()...)
	slogger.WithConcern(s.log, slogger.ConcernAdapterChatDispatch).LogAttrs(
		ctx,
		slog.LevelInfo,
		"adapter.chat.fork_detected",
		append([]slog.Attr{slog.String("concern", "adapter.chat.dispatch")}, attrs...)...,
	)
}
