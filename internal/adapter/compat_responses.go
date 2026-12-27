package adapter

import (
	"context"

	adaptercompat "goodkind.io/clyde/internal/adapter/compat"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
)

// responsesCompatibilityWarnings computes compatibility warnings for the Cursor
// listener. The generic OpenAI listener rejects those fields before dispatch.
func responsesCompatibilityWarnings(
	ctx context.Context,
	responseReq adapteropenai.ResponsesRequest,
	provider adapterresolver.ProviderID,
	droppedTools []string,
	cliCaps *adaptercompat.CLICapabilities,
) adaptercompat.WarningSet {
	if listenerFollowsDocumentedContract(ctx) {
		return adaptercompat.WarningSet{}
	}

	presenceFor := func(param string) int { return responsesProjectionPresence(responseReq, param) }
	warningValues := adaptercompat.ResponsesWarningValues{
		N:          responseReq.N,
		ToolChoice: responseReq.ToolChoice,
		Include:    responseReq.Include,
		Text:       responseReq.Text,
	}
	base := adaptercompat.ComputeWarningsFromResponsesPresence(
		presenceFor,
		warningValues,
		provider,
		adaptercompat.EndpointResponses,
		droppedTools,
	)
	if cliCaps != nil {
		return adaptercompat.ResponsesCLICapabilityWarnings(
			base,
			presenceFor,
			warningValues,
			provider,
			*cliCaps,
		)
	}

	return base
}

// documentedResponsesRejection runs on the generic OpenAI listener before any
// provider request starts. The Cursor listener returns compatibility warnings
// for the same fields instead.
func documentedResponsesRejection(
	responseReq adapteropenai.ResponsesRequest,
	provider adapterresolver.ProviderID,
	droppedTools []string,
	cliCaps *adaptercompat.CLICapabilities,
) *adapterError {
	values := adaptercompat.ResponsesRequestValues{
		N:             responseReq.N,
		ToolChoice:    responseReq.ToolChoice,
		Temperature:   responseReq.Temperature,
		TopP:          responseReq.TopP,
		TopLogprobs:   responseReq.TopLogprobs,
		Background:    responseReq.Background,
		Store:         responseReq.Store,
		ParallelTools: responseReq.ParallelTools,
		Truncation:    responseReq.Truncation,
		ServiceTier:   responseReq.ServiceTier,
		Include:       responseReq.Include,
		Text:          responseReq.Text,
		UnknownKeys:   responseReq.Fields.UnknownResponsesKeys(),
	}
	presenceFor := func(param string) int { return responsesProjectionPresence(responseReq, param) }
	if rejection, rejected := adaptercompat.ResponsesRejection(
		presenceFor,
		values,
		provider,
		droppedTools,
	); rejected {
		return adapterErrRejectedParameter(rejection)
	}

	if cliCaps != nil {
		if rejection, rejected := adaptercompat.ResponsesCLICapabilityRejection(
			presenceFor,
			values,
			provider,
			*cliCaps,
		); rejected {
			return adapterErrRejectedParameter(rejection)
		}
	}

	return nil
}
