package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"goodkind.io/clyde/internal/adapter/content"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/adapter/responsestore"
)

// Only the originating backend can recover opaque reasoning for a saved turn.
type responseHistoryProvider interface {
	RestoreResponseHistory(
		request *resolver.ResolvedRequest,
		input json.RawMessage,
		output json.RawMessage,
	) (json.RawMessage, error)
}

func (s *Server) prepareResponseTurn(
	ctx context.Context,
	request *http.Request,
	chat *ChatRequest,
	droppedTools []string,
	resolved *resolver.ResolvedRequest,
	previous *responsestore.Record,
) (*http.Request, error) {
	if err := s.validateResponsesDispatch(
		ctx,
		request,
		chat,
		resolved.Responses,
		droppedTools,
		resolved,
		resolved.RequestID,
	); err != nil {
		return request, err
	}

	if previous == nil {
		return request, nil
	}

	if failure := checkResponseToolPairs(resolved.OpenAI.Messages); failure != nil {
		return request, failure
	}

	if previous.Provider != resolved.Provider.String() {
		return request.WithContext(withoutReplyReplay(ctx)), nil
	}

	backend, err := s.providerRegistry.Lookup(resolved.Provider)
	if err != nil {
		return request, adapterErrInternal("resolve saved response provider", err)
	}

	restorer, ok := backend.(responseHistoryProvider)
	if !ok {
		return request, nil
	}

	input, err := restorer.RestoreResponseHistory(resolved, previous.Input, previous.Output)
	if err != nil {
		return request, adapterErrInternal("restore saved response reasoning", err)
	}

	if len(input) == 0 {
		return request, nil
	}

	if int64(len(input)) > s.chatRequestBodyLimit(request.URL.Path) {
		return request, previousResponseError(
			"saved response history exceeds the request size limit",
		)
	}

	ctx = context.WithValue(ctx, responsesInputStorageKey{}, input)

	return request.WithContext(ctx), nil
}

func checkResponseToolPairs(messages []ChatMessage) *adapterError {
	answered := make(map[string]bool)

	for _, message := range messages {
		for _, call := range message.ToolCalls {
			if strings.TrimSpace(call.ID) == "" {
				return previousResponseError("a saved tool call requires a call_id")
			}

			if _, found := answered[call.ID]; found {
				return previousResponseError("each tool call needs a distinct call_id")
			}

			answered[call.ID] = false
		}

		if message.Role != string(content.RoleTool) {
			continue
		}

		done, found := answered[message.ToolCallID]
		if !found || done {
			return previousResponseError("each tool result must match one unanswered call_id")
		}

		answered[message.ToolCallID] = true
	}

	for _, done := range answered {
		if !done {
			return previousResponseError("supply one result for each saved tool call")
		}
	}

	return nil
}
