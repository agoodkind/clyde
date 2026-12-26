package compat

import (
	"encoding/json"
	"testing"

	adaptermodel "goodkind.io/clyde/internal/adapter/model"
)

func TestChatCLICapabilityRejection(t *testing.T) {
	t.Parallel()

	caps := CLICapabilities{
		SupportsTemperature:     false,
		SupportsTopP:            false,
		SupportsMaxOutputTokens: false,
		SupportsStopSequences:   false,
		SupportsResponseFormat:  false,
		SupportsToolChoice:      false,
	}

	temp := 0.2
	rejection, rejected := ChatCLICapabilityRejection(
		func(string) int { return 0 },
		ChatRequestValues{Temperature: &temp},
		adaptermodel.BackendAntigravity,
		caps,
	)
	if !rejected || rejection.Param != "temperature" ||
		rejection.Code != RejectionCodeUnsupportedParameter {
		t.Fatalf("got rejection=(%#v, %v), want temperature unsupported", rejection, rejected)
	}

	defaultTemp := 1.0
	if _, rejected := ChatCLICapabilityRejection(
		func(string) int { return 0 },
		ChatRequestValues{Temperature: &defaultTemp},
		adaptermodel.BackendAntigravity,
		caps,
	); rejected {
		t.Fatal("documented default temperature=1 should be accepted")
	}

	rejection, rejected = ChatCLICapabilityRejection(
		func(param string) int {
			if param == "stop" {
				return 3
			}

			return 0
		},
		ChatRequestValues{},
		adaptermodel.BackendAntigravity,
		caps,
	)
	if !rejected || rejection.Param != "stop" {
		t.Fatalf("got rejection=(%#v, %v), want stop unsupported", rejection, rejected)
	}
}

func TestResponsesCLICapabilityRejectionAndWarnings(t *testing.T) {
	t.Parallel()

	caps := CLICapabilities{
		SupportsTemperature:     false,
		SupportsTopP:            false,
		SupportsMaxOutputTokens: false,
		SupportsStopSequences:   false,
		SupportsResponseFormat:  false,
		SupportsToolChoice:      false,
	}

	presence := func(param string) int {
		if param == "max_output_tokens" || param == "tool_choice" {
			return 3
		}

		return 0
	}

	rejection, rejected := ResponsesCLICapabilityRejection(
		presence,
		ResponsesRequestValues{ToolChoice: json.RawMessage(`"required"`)},
		adaptermodel.BackendAntigravity,
		caps,
	)
	if !rejected || rejection.Param != "max_output_tokens" {
		t.Fatalf("got rejection=(%#v, %v), want max_output_tokens unsupported", rejection, rejected)
	}

	warnings := ResponsesCLICapabilityWarnings(
		WarningSet{},
		presence,
		ResponsesWarningValues{N: nil, ToolChoice: json.RawMessage(`"required"`)},
		adaptermodel.BackendAntigravity,
		caps,
	)
	if len(warnings.Slice()) != 2 {
		t.Fatalf("got %d warnings (%#v), want 2", len(warnings.Slice()), warnings.Slice())
	}
}
