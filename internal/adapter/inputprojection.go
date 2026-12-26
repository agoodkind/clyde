package adapter

import (
	"encoding/json"
	"errors"
	"strings"

	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
)

// responsesRequestToChatRequest projects a typed Responses request into
// the ChatRequest the shared resolve pipeline consumes. It carries the
// model, streaming flag, reasoning, sampling, and Responses input fields
// through unchanged, folds `input` into messages, and prepends
// `instructions` as a system message. It splits the raw Responses tools
// array and keeps client function tools. The caller receives the type
// labels for discarded built-in or custom tools.
func responsesRequestToChatRequest(
	responseRequest adapteropenai.ResponsesRequest,
) (ChatRequest, []string, *adapterError) {
	return projectResponsesRequest(responseRequest, nil)
}

func projectResponsesRequest(
	responseRequest adapteropenai.ResponsesRequest,
	messages []ChatMessage,
) (ChatRequest, []string, *adapterError) {
	if strings.TrimSpace(responseRequest.Model) == "" {
		return ChatRequest{}, nil, adapterErrInvalidRequest("model is required", nil)
	}

	if len(responseRequest.DiscoveredTools) == 0 && len(responseRequest.Input) > 0 {
		responseRequest.DiscoveredTools = adapteropenai.ExtractDiscoveredToolsFromInput(
			responseRequest.Input,
		)
	}

	functionTools, droppedTools := adapteropenai.SplitResponsesToolsWithDiscovered(
		responseRequest.Tools,
		responseRequest.DiscoveredTools,
	)
	req := ChatRequest{
		Model:                responseRequest.Model,
		Messages:             messages,
		Input:                responseRequest.Input,
		Stream:               responseRequest.Stream != nil && *responseRequest.Stream,
		StreamOptions:        nil,
		ReasoningEffort:      "",
		Reasoning:            responseRequest.Reasoning,
		Tools:                functionTools,
		ToolChoice:           responseRequest.ToolChoice,
		Functions:            nil,
		FunctionCall:         nil,
		N:                    0,
		User:                 responsesString(responseRequest.User),
		Temperature:          responseRequest.Temperature,
		TopP:                 responseRequest.TopP,
		MaxTokens:            responseRequest.MaxTokens,
		MaxComplTokens:       responseRequest.MaxCompletionTokens,
		MaxOutputTokens:      responseRequest.MaxOutputTokens,
		PresencePenalty:      nil,
		FrequencyPenalty:     nil,
		LogitBias:            nil,
		Logprobs:             nil,
		TopLogprobs:          nil,
		Stop:                 responseRequest.Stop,
		Seed:                 nil,
		ResponseFormat:       nil,
		Audio:                nil,
		Modalities:           nil,
		ParallelTools:        responseRequest.ParallelTools,
		Store:                responseRequest.Store,
		Metadata:             responseRequest.Metadata,
		Include:              responseRequest.Include,
		ServiceTier:          responsesString(responseRequest.ServiceTier),
		Text:                 responseRequest.Text,
		Truncation:           responsesString(responseRequest.Truncation),
		PromptCacheRetention: responsesString(responseRequest.PromptCacheRetention),
	}

	// The Responses input may be a bare JSON string (a single user turn)
	// or the array-of-items shape normalizeRequestMessages folds. Handle
	// the string form here; leave the array form for the shared folder.
	trimmed := strings.TrimSpace(string(responseRequest.Input))
	if len(trimmed) > 0 && trimmed[0] == '"' {
		req.Input = nil
		req.Messages = []ChatMessage{responsesUserMessage(json.RawMessage(trimmed))}
	}

	if normErr := normalizeRequestMessages(&req); normErr != nil {
		if failure, ok := errors.AsType[*adapterError](normErr); ok {
			return ChatRequest{}, nil, failure
		}

		return ChatRequest{}, nil, adapterErrInvalidRequest(normErr.Error(), normErr)
	}

	if instructions := responsesString(responseRequest.Instructions); strings.TrimSpace(
		instructions,
	) != "" {
		req.Messages = append([]ChatMessage{responsesSystemMessage(instructions)}, req.Messages...)
	}

	if len(req.Messages) == 0 {
		return ChatRequest{}, nil, adapterErrInvalidRequest(
			errResponsesProjectionInputRequired.Error(),
			errResponsesProjectionInputRequired,
		)
	}

	return req, droppedTools, nil
}

func responsesString(value *string) string {
	if value == nil {
		return ""
	}

	return *value
}

// responsesSystemMessage builds the system ChatMessage the projection
// prepends from the Responses `instructions` field.
