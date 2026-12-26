package adapter

import (
	"context"
	"errors"
	"slices"

	"goodkind.io/clyde/internal/adapter/files"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/resolver"
)

// A provider opts into binary formats separately from ordinary text.
type attachmentProvider interface {
	AttachmentSupport() openai.AttachmentOptions
}

func (s *Server) resolveFiles(
	ctx context.Context,
	req *ChatRequest,
	resolved *resolver.ResolvedRequest,
) error {
	if resolved.Provider == resolver.ProviderPassthrough {
		if openai.ContainsFile(req.Messages, false) {
			return adapterErrInvalidRequest("file IDs require a provider that resolves files", nil)
		}

		return nil
	}

	var options openai.AttachmentOptions
	if s.providerRegistry != nil {
		if backend, err := s.providerRegistry.Lookup(resolved.Provider); err == nil {
			if supported, ok := backend.(attachmentProvider); ok {
				options = supported.AttachmentSupport()
			}
		}
	}

	if s.token != "" {
		options.Store = &s.deps.Files
	}

	if resolved.VisionCapability != nil && !*resolved.VisionCapability {
		options.AllowImages = false
	}

	messages := slices.Clone(resolved.OpenAI.Messages)
	changed, err := openai.ResolveAttachments(ctx, messages, options)
	if errors.Is(err, files.ErrNotFound) {
		return fileError(err)
	}

	if err != nil {
		return adapterErrInvalidRequest("supply a readable attachment in a supported format", err)
	}

	if changed {
		req.Messages = messages
		req.Input = nil
		resolved.OpenAI.Messages = messages
		resolved.OpenAI.Input = nil
	}

	return nil
}
