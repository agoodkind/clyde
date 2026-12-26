package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
)

// Peek preserves the prefix for native and passthrough requests.
func (s *Server) streamableModel(
	ctx context.Context,
	request *http.Request,
	upload *responsesUpload,
) (string, error) {
	if request.Header.Get("X-Clyde-Backend") != "" || s.providerRegistry == nil {
		return "", nil
	}

	const prefixBytes = 512
	prefix, err := upload.reader.Peek(prefixBytes)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", upload.readError(err)
	}

	model := adapteropenai.LeadingModel(prefix)
	if model == "" {
		return "", nil
	}

	registry := adapterresolver.NewModelRegistryAdapter(s.modelRegistry())
	view, err := registry.Resolve(openAIIngressSurface(ctx), model, "")
	if err == nil && s.canStreamResponses(view.Provider) {
		return model, nil
	}

	// The full resolver handles aliases that require additional request fields.
	return "", nil
}

func (s *Server) streamResponses(
	ctx context.Context,
	hctx *handlerCtx,
	model string,
	source io.Reader,
) error {
	var messages []ChatMessage
	var discoveredTools []json.RawMessage
	var savedInput []json.RawMessage
	request, parseErr := adapteropenai.ReadResponsesRequest(
		source,
		func(item adapteropenai.ResponsesInputMessage, raw json.RawMessage) error {
			if s.token != "" && (s.deps.Responses.Dir != "" || s.deps.OpenAIResponses != nil) {
				savedInput = append(savedInput, bytes.Clone(raw))
			}

			if item.HasDiscoveredTools() {
				discoveredTools = append(discoveredTools, item.Tools)
			}

			var itemErr error
			messages, itemErr = appendInputMessage(messages, item)
			if itemErr != nil {
				return adapterErrInvalidRequest(itemErr.Error(), itemErr)
			}

			return nil
		},
	)
	if parseErr != nil {
		if failure, ok := errors.AsType[*adapterError](parseErr); ok {
			return failure
		}

		return adapterErrInvalidJSON("invalid Responses request", parseErr)
	}

	request.DiscoveredTools = discoveredTools
	if savedInput != nil &&
		(request.Store == nil || *request.Store || hasPreviousResponseID(request)) {
		data, err := json.Marshal(savedInput)
		if err != nil {
			return adapterErrInternal("encode Responses input for storage", err)
		}

		ctx = context.WithValue(ctx, responsesInputStorageKey{}, json.RawMessage(data))
		hctx.Request = hctx.Request.WithContext(ctx)
	}

	if request.Model != model {
		return adapterErrInvalidRequest("conflicting model fields", nil)
	}

	return s.dispatchResponsesInput(ctx, hctx, request, messages, nil, nil)
}
