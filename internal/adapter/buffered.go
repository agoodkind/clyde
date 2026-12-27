package adapter

import (
	"context"
	"net/http"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	adapterruntime "goodkind.io/clyde/internal/adapter/runtime"
)

func (s *Server) writeCollectedChat(
	ctx context.Context,
	writer http.ResponseWriter,
	req resolver.ResolvedRequest,
	result provider.Result,
	events []render.Event,
) *adapterError {
	pending := currentReply(ctx)
	if pending == nil && len(result.UsageNotices) > 0 {
		events = adapterruntime.EventsWithInjectedUsageNotices(ctx, events, result.UsageNotices)
	}

	message := render.CollectMessageWithNativePatchRepresentation(
		events,
		req.Cursor.NativePatchRepresentation(),
	)
	response, err := message.ChatCompletion(
		req.RequestID,
		resolvedRequestAlias(&req),
		result.SystemFingerprint,
		normalizedProviderFinishReason(result),
		result.Usage,
	)
	if err != nil {
		return adapterErrInternal("build chat completion", err)
	}

	if pending != nil {
		if err := s.saveCollectedReply(
			ctx,
			req.Provider.String(),
			&response,
			events,
			result.UsageNotices,
			s.streamReasoningRenderMode(ctx, req.SyntheticThinkingStyle),
		); err != nil {
			return adapterErrInternal("save collected reply", err)
		}
	}

	body, err := marshalChat(ctx, response)
	if err != nil {
		return adapterErrInternal("encode chat completion", err)
	}

	writeJSON(writer, body)

	return nil
}
