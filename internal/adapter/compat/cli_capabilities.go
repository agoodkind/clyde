package compat

import adaptermodel "goodkind.io/clyde/internal/adapter/model"

const maxCLICapabilityWarnings = 4

// CLICapabilities declares which OpenAI sampling, output-cap, and tool fields
// a local provider CLI driver honors natively.
type CLICapabilities struct {
	SupportsTemperature     bool
	SupportsTopP            bool
	SupportsMaxOutputTokens bool
	SupportsStopSequences   bool
	SupportsResponseFormat  bool
	SupportsToolChoice      bool
}

// ChatCLICapabilityRejection checks Chat Completions fields that a provider
// CLI driver cannot honor.
//
// Generic OpenAI listeners call this after ChatRejection when the resolved
// provider executes through a local CLI transport.
//
// Example rejection for unsupported temperature:
//
//	Rejection{Code: "unsupported_parameter", Param: "temperature"}
//
// Results:
//   - rejection: first unsupported CLI parameter and its sanitized message.
//   - rejected: true when a field cannot be honored by the CLI driver.
func ChatCLICapabilityRejection(
	presenceFor func(string) int,
	values ChatRequestValues,
	provider adaptermodel.BackendID,
	caps CLICapabilities,
) (Rejection, bool) {
	column, known := providerColumnFor(provider)
	if !known {
		return noRejection(), false
	}

	checks := []chatFieldCheck{
		{
			param: paramTemperature,
			unsupported: func() bool {
				return !caps.SupportsTemperature && numberDiffers(values.Temperature, 1)
			},
		},
		{
			param: paramTopP,
			unsupported: func() bool {
				return !caps.SupportsTopP && numberDiffers(values.TopP, 1)
			},
		},
		{
			param: paramMaxTokens,
			unsupported: func() bool {
				return !caps.SupportsMaxOutputTokens && presenceSet(presenceFor(paramMaxTokens))
			},
		},
		{
			param: paramMaxCompletionTokens,
			unsupported: func() bool {
				return !caps.SupportsMaxOutputTokens &&
					presenceSet(presenceFor(paramMaxCompletionTokens))
			},
		},
		{
			param: paramMaxOutputTokens,
			unsupported: func() bool {
				return !caps.SupportsMaxOutputTokens &&
					presenceSet(presenceFor(paramMaxOutputTokens))
			},
		},
		{
			param: paramStop,
			unsupported: func() bool {
				return !caps.SupportsStopSequences && valueSet(presenceFor(paramStop))
			},
		},
		{
			param: paramToolChoice,
			unsupported: func() bool {
				return !caps.SupportsToolChoice && !choiceIsAuto(values.ToolChoice)
			},
		},
		{
			param: "response_format",
			unsupported: func() bool {
				return !caps.SupportsResponseFormat && !responseFormatIsText(values.ResponseFormat)
			},
		},
	}

	for _, check := range checks {
		if check.unsupported() {
			return unsupportedParameter(check.param, column), true
		}
	}

	return noRejection(), false
}

// ResponsesCLICapabilityRejection checks Responses fields that a provider CLI
// driver cannot honor.
//
// Generic OpenAI listeners call this after ResponsesRejection when the
// resolved provider executes through a local CLI transport.
//
// Example rejection for unsupported max_output_tokens:
//
//	Rejection{Code: "unsupported_parameter", Param: "max_output_tokens"}
//
// Results:
//   - rejection: first unsupported CLI parameter and its sanitized message.
//   - rejected: true when a field cannot be honored by the CLI driver.
func ResponsesCLICapabilityRejection(
	presenceFor func(string) int,
	values ResponsesRequestValues,
	provider adaptermodel.BackendID,
	caps CLICapabilities,
) (Rejection, bool) {
	column, known := providerColumnFor(provider)
	if !known {
		return noRejection(), false
	}

	checks := []chatFieldCheck{
		{
			param: paramTemperature,
			unsupported: func() bool {
				return !caps.SupportsTemperature &&
					valueSet(presenceFor(paramTemperature)) &&
					numberDiffers(values.Temperature, 1)
			},
		},
		{
			param: paramTopP,
			unsupported: func() bool {
				return !caps.SupportsTopP &&
					valueSet(presenceFor(paramTopP)) &&
					numberDiffers(values.TopP, 1)
			},
		},
		{
			param: paramMaxOutputTokens,
			unsupported: func() bool {
				return !caps.SupportsMaxOutputTokens &&
					valueSet(presenceFor(paramMaxOutputTokens))
			},
		},
		{
			param: paramToolChoice,
			unsupported: func() bool {
				return !caps.SupportsToolChoice &&
					valueSet(presenceFor(paramToolChoice)) &&
					!choiceIsAuto(values.ToolChoice)
			},
		},
	}

	for _, check := range checks {
		if check.unsupported() {
			return unsupportedParameter(check.param, column), true
		}
	}

	return noRejection(), false
}

// ResponsesCLICapabilityWarnings builds sanitized warnings for Responses
// fields that a provider CLI driver omits or overrides.
//
// Cursor BYOK listeners merge these warnings with the base WarningSet instead
// of rejecting the request with HTTP 400.
//
// Example warning entry:
//
//	CompatibilityWarning{Code: "field_omitted", Param: "temperature"}
//
// Results:
//   - warnings: WarningSet combining base warnings with CLI capability notices.
func ResponsesCLICapabilityWarnings(
	base WarningSet,
	presenceFor func(string) int,
	values ResponsesWarningValues,
	provider adaptermodel.BackendID,
	caps CLICapabilities,
) WarningSet {
	column, known := providerColumnFor(provider)
	if !known {
		return base
	}

	label := backendLabel(column)
	combined := make([]CompatibilityWarning, 0, len(base.warnings)+maxCLICapabilityWarnings)
	combined = append(combined, base.warnings...)

	if !caps.SupportsTemperature && valueSet(presenceFor(paramTemperature)) {
		combined = append(
			combined,
			CompatibilityWarning{
				Code:        warningCodeOmitted,
				Param:       paramTemperature,
				Disposition: dispositionLabelOmitted,
				Message:     "temperature is not supported by the " + label + " cli backend and was omitted",
			},
		)
	}

	if !caps.SupportsTopP && valueSet(presenceFor(paramTopP)) {
		combined = append(
			combined,
			CompatibilityWarning{
				Code:        warningCodeOmitted,
				Param:       paramTopP,
				Disposition: dispositionLabelOmitted,
				Message:     "top_p is not supported by the " + label + " cli backend and was omitted",
			},
		)
	}

	if !caps.SupportsMaxOutputTokens && valueSet(presenceFor(paramMaxOutputTokens)) {
		combined = append(
			combined,
			CompatibilityWarning{
				Code:        warningCodeOmitted,
				Param:       paramMaxOutputTokens,
				Disposition: dispositionLabelOmitted,
				Message:     "max_output_tokens is not supported by the " + label + " cli backend and was omitted",
			},
		)
	}

	if !caps.SupportsToolChoice && valueSet(presenceFor(paramToolChoice)) &&
		!choiceIsAuto(values.ToolChoice) {
		combined = append(
			combined,
			CompatibilityWarning{
				Code:        warningCodeOverridden,
				Param:       paramToolChoice,
				Disposition: dispositionLabelOverridden,
				Message:     "tool_choice is not supported by the " + label + " cli backend and was replaced with auto",
			},
		)
	}

	return newWarningSet(combined)
}
