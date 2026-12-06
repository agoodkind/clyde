package adapter

import (
	"context"

	adapterrender "goodkind.io/clyde/internal/adapter/render"
)

func (s *Server) streamReasoningRenderMode(
	ctx context.Context,
	modelOverride *bool,
) adapterrender.ReasoningRenderMode {
	blockquotes := modelOverride
	if blockquotes == nil {
		blockquotes = s.cfg.RenderSyntheticThinking
	}

	if ingressLabelFromContext(ctx) == "cursor" && (blockquotes == nil || *blockquotes) {
		return adapterrender.ReasoningRenderModeDualSurface
	}

	return adapterrender.ReasoningRenderModeReasoningContentOnly
}
