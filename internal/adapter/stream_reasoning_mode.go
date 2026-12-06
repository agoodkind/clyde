package adapter

import (
	"context"

	adapterrender "goodkind.io/clyde/internal/adapter/render"
)

func (s *Server) streamReasoningRenderMode(ctx context.Context) adapterrender.ReasoningRenderMode {
	blockquotes := s.cfg.RenderSyntheticThinking
	if ingressLabelFromContext(ctx) == "cursor" && (blockquotes == nil || *blockquotes) {
		return adapterrender.ReasoningRenderModeDualSurface
	}

	return adapterrender.ReasoningRenderModeReasoningContentOnly
}
