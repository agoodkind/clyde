package adapter

import (
	"context"
	"errors"
	"net/http"

	"goodkind.io/clyde/internal/adapter/openaiimport"
	"goodkind.io/clyde/internal/adapter/responsestore"
)

const openAIProjectProvider = "openai_project"

func (s *Server) importOpenAIResponse(
	ctx context.Context,
	id string,
) (responsestore.Record, *adapterError) {
	response, err := s.deps.OpenAIResponses.RetrieveHistory(ctx, id)
	if err != nil {
		return responsestore.Record{}, openAIResponseImportError(err)
	}

	return responsestore.Record{
		ID:           response.ID,
		Input:        response.Input,
		Output:       response.Output,
		Provider:     openAIProjectProvider,
		UpstreamID:   response.ID,
		Instructions: "",
	}, nil
}

func openAIResponseImportError(err error) *adapterError {
	if errors.Is(err, openaiimport.ErrCredentials) || errors.Is(err, openaiimport.ErrInvalidID) ||
		errors.Is(err, openaiimport.ErrIncomplete) || errors.Is(err, openaiimport.ErrLimit) {
		return previousResponseError(err.Error())
	}

	if upstream, ok := errors.AsType[*openaiimport.HTTPError](err); ok &&
		upstream.StatusCode == http.StatusNotFound {
		failure := savedResponseError(responsestore.ErrNotFound)
		failure.Param = previousResponseParam

		return failure
	}

	failure := adapterErrUpstreamFailed("openai", err.Error(), err)
	failure.Param = previousResponseParam

	return failure
}
