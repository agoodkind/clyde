package adapter

import (
	"context"

	adapterrender "goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/config"
)

func (s *Server) streamReasoningRenderMode(
	ctx context.Context,
	modelOverride config.SyntheticThinkingStyle,
) adapterrender.ReasoningRenderMode {
	if replyReplaySkipped(ctx) || ingressLabelFromContext(ctx) != "cursor" {
		return adapterrender.ReasoningRenderModeReasoningContentOnly
	}

	style := modelOverride
	if style == "" {
		style = s.cfg.SyntheticThinkingStyle.Resolve(s.cfg.RenderSyntheticThinking)
	}

	if style == config.SyntheticThinkingDetails {
		return adapterrender.ReasoningRenderModeDetails
	}

	if style == config.SyntheticThinkingOff {
		return adapterrender.ReasoningRenderModeReasoningContentOnly
	}

	return adapterrender.ReasoningRenderModeDualSurface
}
