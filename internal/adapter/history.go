package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/responsestore"
	"goodkind.io/clyde/internal/clock"
)

const previousResponseParam = "previous_response_id"

func hasSavedResponseID(request openai.ResponsesRequest) bool {
	return request.PreviousResponseID != nil &&
		strings.HasPrefix(strings.TrimSpace(*request.PreviousResponseID), responsestore.IDPrefix)
}

func responsesProjectionPresence(request openai.ResponsesRequest, param string) int {
	if param == previousResponseParam && hasSavedResponseID(request) {
		return int(openai.ResponsesFieldAbsent)
	}

	return int(request.Fields.Presence(param))
}

func (s *Server) restoreResponseHistory(
	ctx context.Context,
	hctx *handlerCtx,
	request *openai.ResponsesRequest,
) (*responsestore.Record, *adapterError) {
	if !hasSavedResponseID(*request) {
		return nil, nil
	}

	if s.token == "" || s.deps.Responses.Dir == "" {
		return nil, previousResponseError("saved responses require an authenticated Clyde listener")
	}

	record, err := s.deps.Responses.Read(
		ctx,
		strings.TrimSpace(*request.PreviousResponseID),
		clock.Now(),
	)
	if err != nil {
		failure := savedResponseError(err)
		failure.Param = previousResponseParam

		return nil, failure
	}

	input := request.Input
	if streamed, ok := ctx.Value(responsesInputStorageKey{}).(json.RawMessage); ok {
		input = streamed
	}

	var next []json.RawMessage
	if err := json.Unmarshal(savedResponseInput(input), &next); err != nil {
		return nil, adapterErrInvalidRequest("invalid continuation input", err)
	}

	history, err := appendResponseHistory(ctx, record.Input, record.Output, next)
	if err != nil {
		return nil, adapterErrInternal("rebuild saved response history", err)
	}

	limit := s.chatRequestBodyLimit(hctx.Request.URL.Path)
	if limit > 0 && int64(len(history)) > limit {
		return nil, previousResponseError("saved response history exceeds the request size limit")
	}

	request.Input = history

	return &record, nil
}

func previousResponseError(message string) *adapterError {
	failure := adapterErrInvalidRequest(message, nil)
	failure.Param = previousResponseParam

	return failure
}

type historicalResponse struct {
	Output []json.RawMessage `json:"output"`
}

type historicalResponseItem struct {
	Type string `json:"type"`
}

func appendResponseHistory(
	ctx context.Context,
	input json.RawMessage,
	output json.RawMessage,
	next []json.RawMessage,
) (json.RawMessage, error) {
	var previousInput []json.RawMessage
	if err := json.Unmarshal(input, &previousInput); err != nil {
		slog.WarnContext(ctx, "adapter.responses.history_input_invalid", "err", err)

		return nil, fmt.Errorf("read saved response input: %w", err)
	}

	var response historicalResponse
	if err := json.Unmarshal(output, &response); err != nil {
		slog.WarnContext(ctx, "adapter.responses.history_output_invalid", "err", err)

		return nil, fmt.Errorf("read saved response output: %w", err)
	}

	items := make([]json.RawMessage, 0, len(previousInput)+len(response.Output)+len(next))
	items, err := appendPortableItems(ctx, items, previousInput)
	if err != nil {
		return nil, err
	}

	items, err = appendPortableItems(ctx, items, response.Output)
	if err != nil {
		return nil, err
	}

	data, err := json.Marshal(append(items, next...))
	if err != nil {
		slog.WarnContext(ctx, "adapter.responses.history_encoding_failed", "err", err)

		return nil, fmt.Errorf("encode saved response history: %w", err)
	}

	return data, nil
}

func appendPortableItems(
	ctx context.Context,
	destination []json.RawMessage,
	source []json.RawMessage,
) ([]json.RawMessage, error) {
	for _, raw := range source {
		var item historicalResponseItem
		if err := json.Unmarshal(raw, &item); err != nil {
			slog.WarnContext(ctx, "adapter.responses.history_item_invalid", "err", err)

			return nil, fmt.Errorf("read saved response item: %w", err)
		}

		if item.Type == "reasoning" || item.Type == "compaction" {
			continue
		}

		destination = append(destination, raw)
	}

	return destination, nil
}
