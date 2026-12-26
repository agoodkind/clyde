package adapter

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/adapter/responsestore"
	"goodkind.io/clyde/internal/clock"
)

type responsesInputStorageKey struct{}

const storedResponseHeader = "X-Clyde-Response-Id"

func newSavedResponseID() string {
	return responsestore.IDPrefix + strings.TrimPrefix(newRequestID(), "chatcmpl-")
}

func (s *Server) savesResponses(request *openai.ResponsesRequest) bool {
	return s.deps.Responses.Dir != "" && s.token != "" && request != nil &&
		(request.Store == nil || *request.Store)
}

func (s *Server) responseSaver(
	ctx context.Context,
	resolved resolver.ResolvedRequest,
) func(*openai.ResponsesResponse) error {
	if !s.savesResponses(resolved.Responses) {
		return nil
	}

	input := resolved.Responses.Input
	if projected, ok := ctx.Value(responsesInputStorageKey{}).(json.RawMessage); ok {
		input = projected
	}

	record := responseStorageRecord("", resolved, input)

	return func(response *openai.ResponsesResponse) error {
		response.Store = json.RawMessage("true")
		output, err := json.Marshal(response)
		if err != nil {
			slog.WarnContext(ctx, "adapter.responses.saved_encoding_failed", "err", err)

			return fmt.Errorf("encode saved response: %w", err)
		}

		record.ID = response.ID
		record.Output = output

		return s.deps.Responses.Save(ctx, record, clock.Now())
	}
}

func responseStorageRecord(
	responseID string,
	resolved resolver.ResolvedRequest,
	input json.RawMessage,
) responsestore.Record {
	return responsestore.Record{
		ID:           responseID,
		Input:        savedResponseInput(input),
		Output:       nil,
		Provider:     resolved.Provider.String(),
		UpstreamID:   "",
		Instructions: *cmp.Or(resolved.Responses.Instructions, new(string)),
	}
}

func savedResponseInput(input json.RawMessage) json.RawMessage {
	raw := bytes.TrimSpace(input)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return json.RawMessage("[]")
	}

	if raw[0] == '"' {
		item := append([]byte(`[{"type":"message","role":"user","content":`), raw...)

		return append(item, '}', ']')
	}

	return raw
}

func (s *Server) storedResponse(ctx context.Context, request *handlerCtx) error {
	responseID := request.Request.PathValue("id")
	switch request.Request.Method {
	case http.MethodGet:
		response, err := s.deps.Responses.Read(ctx, responseID, clock.Now())
		if err != nil {
			return savedResponseError(err)
		}

		writeJSON(request.Writer, response.Output)
	case http.MethodDelete:
		if err := s.deps.Responses.Delete(ctx, responseID, clock.Now()); err != nil {
			return savedResponseError(err)
		}

		var deleted struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			Deleted bool   `json:"deleted"`
		}
		deleted.ID = responseID
		deleted.Object = "response"
		deleted.Deleted = true
		data, err := json.Marshal(deleted)
		if err != nil {
			return adapterErrInternal("encode deleted response", err)
		}

		writeJSON(request.Writer, data)
	default:
		return newAdapterError(adapterErrorMethodNotAllowed, "GET or DELETE required")
	}

	return nil
}

func savedResponseError(err error) *adapterError {
	if errors.Is(err, responsestore.ErrNotFound) {
		failure := newAdapterError("response_not_found", responsestore.ErrNotFound.Error())
		failure.HTTPStatus = http.StatusNotFound
		failure.Code = "response_not_found"

		return failure
	}

	return adapterErrInternal("access saved response", err)
}
