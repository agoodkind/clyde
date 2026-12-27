package compat

import (
	"encoding/json"
	"strings"
	"testing"

	adaptermodel "goodkind.io/clyde/internal/adapter/model"
)

type fieldPresence int

const (
	presenceAbsent fieldPresence = iota
	presenceNull
	presenceEmpty
	presenceZero
	presencePresent
)

func presence(raw json.RawMessage) fieldPresence {
	switch strings.TrimSpace(string(raw)) {
	case "":
		return presenceAbsent
	case "null":
		return presenceNull
	case `""`, "[]", "{}":
		return presenceEmpty
	case "0":
		return presenceZero
	default:
		return presencePresent
	}
}

func ComputeWarnings(
	body []byte,
	provider adaptermodel.BackendID,
	endpoint Endpoint,
	unsupportedTools []string,
) WarningSet {
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(body, &fields); err != nil {
		return WarningSet{warnings: nil}
	}

	var include []string
	if rawInclude, ok := fields["include"]; ok {
		_ = json.Unmarshal(rawInclude, &include)
	}

	return ComputeWarningsFromResponsesPresence(
		func(param string) int { return int(presence(fields[param])) },
		ResponsesWarningValues{N: nil, ToolChoice: fields["tool_choice"], Include: include},
		provider,
		endpoint,
		unsupportedTools,
	)
}

func TestPresenceDistinguishesAllClasses(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  json.RawMessage
		want fieldPresence
	}{
		{name: "absent_nil", raw: nil, want: presenceAbsent},
		{name: "absent_empty", raw: json.RawMessage(""), want: presenceAbsent},
		{name: "null", raw: json.RawMessage("null"), want: presenceNull},
		{name: "empty_string", raw: json.RawMessage(`""`), want: presenceEmpty},
		{name: "empty_array", raw: json.RawMessage("[]"), want: presenceEmpty},
		{name: "empty_object", raw: json.RawMessage("{}"), want: presenceEmpty},
		{name: "zero", raw: json.RawMessage("0"), want: presenceZero},
		{name: "false_present", raw: json.RawMessage("false"), want: presencePresent},
		{name: "number_present", raw: json.RawMessage("0.5"), want: presencePresent},
		{name: "string_present", raw: json.RawMessage(`"x"`), want: presencePresent},
	}
	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				if got := presence(tc.raw); got != tc.want {
					t.Fatalf("presence(%q) = %d, want %d", string(tc.raw), got, tc.want)
				}
			},
		)
	}
}

func warningParams(warnings []CompatibilityWarning) []string {
	params := make([]string, 0, len(warnings))
	for _, warning := range warnings {
		params = append(params, warning.Param)
	}

	return params
}

func TestComputeWarningsCodexOmittedFieldsInCanonicalOrder(t *testing.T) {
	t.Parallel()
	// prompt_cache_retention is placed first in the body so raw key order
	// cannot leak into the warning order; the catalog order must win.
	body := []byte(
		`{"prompt_cache_retention":"24h","stop":["x"],"top_p":0.9,"temperature":0.5,"max_output_tokens":10,"model":"gpt"}`,
	)
	set := ComputeWarnings(body, adaptermodel.BackendCodex, EndpointResponses, nil)
	if set.Empty() {
		t.Fatalf("expected warnings, got none")
	}

	got := warningParams(set.Slice())
	want := []string{"temperature", "top_p", "prompt_cache_retention", "max_output_tokens", "stop"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("params = %v, want %v", got, want)
	}

	for _, warning := range set.Slice() {
		if warning.Code != "field_omitted" || warning.Disposition != "omitted" {
			t.Fatalf("warning = %+v, want field_omitted/omitted", warning)
		}

		if strings.Contains(warning.Message, "0.5") || strings.Contains(warning.Message, "10") {
			t.Fatalf("warning message leaked a value: %q", warning.Message)
		}
	}
}

func TestComputeWarningsAnthropicOmittedFields(t *testing.T) {
	t.Parallel()
	body := []byte(
		`{"model":"claude","include":["reasoning.encrypted_content"],"service_tier":"flex"}`,
	)

	for _, provider := range []adaptermodel.BackendID{
		adaptermodel.BackendAnthropic,
		adaptermodel.BackendClaude,
	} {
		set := ComputeWarnings(body, provider, EndpointResponses, nil)
		got := warningParams(set.Slice())
		want := []string{"service_tier", "include"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("provider %s params = %v, want %v", provider, got, want)
		}

		for _, warning := range set.Slice() {
			if !strings.Contains(warning.Message, "anthropic") {
				t.Fatalf(
					"provider %s message = %q, want anthropic backend",
					provider,
					warning.Message,
				)
			}
		}
	}
}

func TestComputeWarningsStoreOverrideForCodex(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt","store":true}`)
	set := ComputeWarnings(body, adaptermodel.BackendCodex, EndpointResponses, nil)
	slice := set.Slice()
	if len(slice) != 1 {
		t.Fatalf("warnings = %v, want one store override", slice)
	}

	warning := slice[0]
	if warning.Param != "store" || warning.Code != "field_overridden" ||
		warning.Disposition != "overridden" {
		t.Fatalf("store warning = %+v", warning)
	}
}

func TestComputeWarningsCodexToolChoiceOverridesUnsupportedValues(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name       string
		toolChoice string
	}{
		{name: "none", toolChoice: `"none"`},
		{name: "required", toolChoice: `"required"`},
		{name: "required function", toolChoice: `{"type":"function","name":"secret-tool-choice"}`},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				t.Parallel()
				body := []byte(`{"model":"gpt","tool_choice":` + test.toolChoice + `}`)
				warnings := ComputeWarnings(
					body,
					adaptermodel.BackendCodex,
					EndpointResponses,
					nil,
				).Slice()
				if len(warnings) != 1 {
					t.Fatalf("warnings = %v, want one tool_choice override", warnings)
				}

				warning := warnings[0]
				if warning.Param != "tool_choice" || warning.Code != "field_overridden" ||
					warning.Disposition != "overridden" {
					t.Fatalf("tool_choice warning = %+v", warning)
				}

				if warning.Message != "tool_choice is not supported by the codex backend and was replaced with auto" {
					t.Fatalf("tool_choice message = %q", warning.Message)
				}

				if strings.Contains(warning.Message, "secret-tool-choice") {
					t.Fatalf("tool_choice warning leaked request data: %q", warning.Message)
				}
			},
		)
	}
}

func TestComputeWarningsCodexToolChoiceAutoAndAbsentDoNotWarn(t *testing.T) {
	t.Parallel()

	for _, body := range [][]byte{
		[]byte(`{"model":"gpt"}`),
		[]byte(`{"model":"gpt","tool_choice":null}`),
		[]byte(`{"model":"gpt","tool_choice":"auto"}`),
	} {
		if warnings := ComputeWarnings(
			body,
			adaptermodel.BackendCodex,
			EndpointResponses,
			nil,
		); !warnings.Empty() {
			t.Fatalf("body=%s warnings=%v", body, warnings.Slice())
		}
	}
}

func TestComputeWarningsPromptCacheKeyUsesClydeIdentityMessage(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt","prompt_cache_key":"secret-cache-key"}`)
	warnings := ComputeWarnings(body, adaptermodel.BackendCodex, EndpointResponses, nil).Slice()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want one prompt_cache_key override", warnings)
	}

	warning := warnings[0]
	if warning.Message != "prompt_cache_key is replaced with Clyde-owned cache identity for the codex backend" {
		t.Fatalf("prompt_cache_key message = %q", warning.Message)
	}

	if strings.Contains(warning.Message, "secret-cache-key") {
		t.Fatalf("prompt_cache_key warning leaked request data: %q", warning.Message)
	}
}

func TestComputeWarningsStoreOmittedForAnthropic(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"claude","store":true}`)
	set := ComputeWarnings(body, adaptermodel.BackendAnthropic, EndpointResponses, nil)
	slice := set.Slice()
	if len(slice) != 1 || slice[0].Param != "store" || slice[0].Code != "field_omitted" {
		t.Fatalf("store warning = %+v, want field_omitted", slice)
	}
}

func TestComputeWarningsAntigravityOmittedFieldsAndTools(t *testing.T) {
	t.Parallel()
	body := []byte(
		`{"model":"gemini-fixture","temperature":1.5,"top_p":0.9,"max_output_tokens":128,"stop":["END"],"service_tier":"flex","include":["message.output_text.logprobs"],"store":true}`,
	)
	set := ComputeWarnings(
		body,
		adaptermodel.BackendAntigravity,
		EndpointResponses,
		[]string{"file_search"},
	)
	got := warningParams(set.Slice())
	want := []string{"service_tier", "include", "store", "tools"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("antigravity params = %v, want %v", got, want)
	}

	for _, warning := range set.Slice()[:3] {
		if !strings.Contains(warning.Message, "antigravity") {
			t.Fatalf("warning message = %q, want antigravity backend", warning.Message)
		}
	}

	if set.Slice()[3].Code != "tool_unsupported" {
		t.Fatalf("tool warning = %+v, want tool_unsupported", set.Slice()[3])
	}

	supportedBody := []byte(`{"model":"gemini-fixture","include":["reasoning.encrypted_content"]}`)
	supportedSet := ComputeWarnings(
		supportedBody,
		adaptermodel.BackendAntigravity,
		EndpointResponses,
		[]string{"web_search"},
	)
	if !supportedSet.Empty() {
		t.Fatalf(
			"antigravity supported web_search and encrypted reasoning warnings = %+v, want empty",
			supportedSet.Slice(),
		)
	}
}

func TestChatAndResponsesRejectionForAntigravity(t *testing.T) {
	t.Parallel()
	highTemp := 1.5
	presence := func(param string) int {
		if param == "temperature" {
			return int(presencePresent)
		}

		return int(presenceAbsent)
	}

	if rejection, rejected := ChatRejection(
		presence,
		ChatRequestValues{Temperature: &highTemp},
		adaptermodel.BackendAntigravity,
	); rejected {
		t.Fatalf("Antigravity Chat rejected temperature=1.5: %+v", rejection)
	}

	if rejection, rejected := ResponsesRejection(
		presence,
		ResponsesRequestValues{Temperature: &highTemp},
		adaptermodel.BackendAntigravity,
		nil,
	); rejected {
		t.Fatalf("Antigravity Responses rejected temperature=1.5: %+v", rejection)
	}

	storeTrue := true
	storePresence := func(param string) int {
		if param == "store" {
			return int(presencePresent)
		}

		return int(presenceAbsent)
	}

	chatRejection, rejected := ChatRejection(
		storePresence,
		ChatRequestValues{Store: &storeTrue},
		adaptermodel.BackendAntigravity,
	)
	if !rejected || chatRejection.Param != "store" ||
		!strings.Contains(chatRejection.Message, "antigravity") {
		t.Fatalf("Antigravity Chat store rejection = %v %+v", rejected, chatRejection)
	}

	respRejection, rejected := ResponsesRejection(
		storePresence,
		ResponsesRequestValues{Store: &storeTrue},
		adaptermodel.BackendAntigravity,
		nil,
	)
	if !rejected || respRejection.Param != "store" ||
		!strings.Contains(respRejection.Message, "antigravity") {
		t.Fatalf("Antigravity Responses store rejection = %v %+v", rejected, respRejection)
	}
}

func TestComputeWarningsNullTreatedAsAbsent(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt","temperature":null}`)
	set := ComputeWarnings(body, adaptermodel.BackendCodex, EndpointResponses, nil)
	if !set.Empty() {
		t.Fatalf("null temperature warned: %v", set.Slice())
	}
}

func TestComputeWarningsZeroTemperatureWarns(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt","temperature":0}`)
	set := ComputeWarnings(body, adaptermodel.BackendCodex, EndpointResponses, nil)
	slice := set.Slice()
	if len(slice) != 1 || slice[0].Param != "temperature" {
		t.Fatalf("zero temperature warnings = %v, want temperature", slice)
	}
}

func TestComputeWarningsPassthroughYieldsNone(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"x","temperature":0.5,"store":true,"include":["a"]}`)
	set := ComputeWarnings(body, adaptermodel.BackendPassthroughOverride, EndpointResponses, nil)
	if !set.Empty() {
		t.Fatalf("passthrough warned: %v", set.Slice())
	}
}

func TestComputeWarningsChatEndpointYieldsNone(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt","temperature":0.5}`)
	set := ComputeWarnings(body, adaptermodel.BackendCodex, EndpointChat, nil)
	if !set.Empty() {
		t.Fatalf("chat endpoint warned: %v", set.Slice())
	}
}

func TestComputeWarningsTranslateFieldsNeverWarn(t *testing.T) {
	t.Parallel()
	body := []byte(
		`{"model":"gpt","input":"hi","instructions":"be terse","tools":[],"metadata":{},"parallel_tool_calls":true}`,
	)
	set := ComputeWarnings(body, adaptermodel.BackendCodex, EndpointResponses, nil)
	if !set.Empty() {
		t.Fatalf("translate-only body warned: %v", set.Slice())
	}
}

func TestComputeWarningsToolUnsupportedAfterFieldWarnings(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt","temperature":0.5}`)
	set := ComputeWarnings(
		body,
		adaptermodel.BackendCodex,
		EndpointResponses,
		[]string{"web_search"},
	)
	slice := set.Slice()
	if len(slice) != 2 {
		t.Fatalf("warnings = %+v, want temperature then tool_unsupported", slice)
	}

	if slice[0].Param != "temperature" || slice[0].Code != "field_omitted" {
		t.Fatalf("first warning = %+v, want field warning first", slice[0])
	}

	tool := slice[1]
	if tool.Code != "tool_unsupported" || tool.Param != "tools" || tool.Disposition != "omitted" {
		t.Fatalf("tool warning = %+v, want tool_unsupported/tools/omitted", tool)
	}

	if !strings.Contains(tool.Message, "web_search") {
		t.Fatalf("tool message = %q, want the dropped type", tool.Message)
	}
}

func TestComputeWarningsDedupsRepeatedToolTypes(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt"}`)
	set := ComputeWarnings(
		body,
		adaptermodel.BackendCodex,
		EndpointResponses,
		[]string{"web_search", "web_search"},
	)
	slice := set.Slice()
	if len(slice) != 1 || slice[0].Code != "tool_unsupported" {
		t.Fatalf("warnings = %+v, want one deduped tool_unsupported", slice)
	}
}

func TestComputeWarningsToolUnsupportedIgnoredForChatEndpoint(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt"}`)
	set := ComputeWarnings(body, adaptermodel.BackendCodex, EndpointChat, []string{"web_search"})
	if !set.Empty() {
		t.Fatalf("chat endpoint warned on tools: %v", set.Slice())
	}
}

func TestHeadersAreCompactJSONPerWarning(t *testing.T) {
	t.Parallel()
	body := []byte(`{"model":"gpt","temperature":0.5,"top_p":0.9}`)
	set := ComputeWarnings(body, adaptermodel.BackendCodex, EndpointResponses, nil)
	headers := set.Headers()
	if len(headers) != 2 {
		t.Fatalf("headers = %v, want two", headers)
	}

	for _, header := range headers {
		if strings.Contains(header, "\n") || strings.Contains(header, `": `) ||
			strings.Contains(header, `", `) {
			t.Fatalf("header not compact: %q", header)
		}

		var warning CompatibilityWarning
		if err := json.Unmarshal([]byte(header), &warning); err != nil {
			t.Fatalf("header %q not valid JSON: %v", header, err)
		}

		if warning.Param == "" {
			t.Fatalf("header %q missing param", header)
		}
	}
}

func TestEmptySetHasNoHeaders(t *testing.T) {
	t.Parallel()
	set := ComputeWarnings(
		[]byte(`{"model":"gpt"}`),
		adaptermodel.BackendCodex,
		EndpointResponses,
		nil,
	)
	if !set.Empty() {
		t.Fatalf("unexpected warnings: %v", set.Slice())
	}

	if headers := set.Headers(); len(headers) != 0 {
		t.Fatalf("empty set headers = %v, want none", headers)
	}
}

func TestDedupWarningsByCodeAndParam(t *testing.T) {
	t.Parallel()
	in := []CompatibilityWarning{
		{Code: "field_omitted", Param: "temperature", Disposition: "omitted", Message: "a"},
		{Code: "field_omitted", Param: "temperature", Disposition: "omitted", Message: "b"},
		{Code: "field_omitted", Param: "top_p", Disposition: "omitted", Message: "c"},
	}
	out := dedupWarnings(in)
	if len(out) != 2 {
		t.Fatalf("dedup len = %d, want 2 (%v)", len(out), out)
	}

	if out[0].Param != "temperature" || out[0].Message != "a" || out[1].Param != "top_p" {
		t.Fatalf("dedup kept wrong entries: %v", out)
	}
}

func TestCapWarningsEnforcesCountCap(t *testing.T) {
	t.Parallel()

	in := make([]CompatibilityWarning, 0, maxWarnings+5)
	for i := 0; i < maxWarnings+5; i++ {
		in = append(
			in,
			CompatibilityWarning{
				Code:        "field_omitted",
				Param:       "p" + strings.Repeat("x", i%3),
				Disposition: "omitted",
				Message:     "m",
			},
		)
	}

	out := capWarnings(in)
	if len(out) > maxWarnings {
		t.Fatalf("cap len = %d, want at most %d", len(out), maxWarnings)
	}
}

func TestCapWarningsEnforcesByteBudget(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("z", 2000)
	in := make([]CompatibilityWarning, 0, 10)

	for i := 0; i < 10; i++ {
		in = append(
			in,
			CompatibilityWarning{
				Code:        "field_omitted",
				Param:       "temperature",
				Disposition: "omitted",
				Message:     long,
			},
		)
	}

	out := capWarnings(in)
	total := 0

	for _, warning := range out {
		total += len(warningHeader(warning))
	}

	if total > maxHeaderBytes {
		t.Fatalf("total header bytes = %d, want at most %d", total, maxHeaderBytes)
	}

	if len(out) >= len(in) {
		t.Fatalf("byte budget did not drop any overflow: kept %d of %d", len(out), len(in))
	}
}
