package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// WireParityResult captures differences between an outbound Anthropic request
// and its selected learned [WireFlavor].
type WireParityResult struct {
	MissingBodyFields   []string
	MissingNestedFields []string
	MissingBetaFlags    []string
	ExtraBetaFlags      []string
	SuppressedBetaFlags []string
	MissingHeaders      []string
}

// HasMismatch reports whether any unexpected body, nested-field, beta-flag,
// or static-header drift was detected.
//
// Intentionally suppressed beta flags recorded in SuppressedBetaFlags do not
// count as a mismatch on their own.
//
// Example result with a missing required body field:
//
//	WireParityResult{MissingBodyFields: []string{"model"}}
//
// Result:
//
//	true
func (r WireParityResult) HasMismatch() bool {
	return len(r.MissingBodyFields) > 0 ||
		len(r.MissingNestedFields) > 0 ||
		len(r.MissingBetaFlags) > 0 ||
		len(r.ExtraBetaFlags) > 0 ||
		len(r.MissingHeaders) > 0
}

type nestedRequiredField struct {
	parent string
	child  string
}

var anthropicNestedRequiredFields = []nestedRequiredField{
	{parent: "data_flow", child: "previous_message_ids"},
	{parent: "diagnostics", child: "previous_message_id"},
	{parent: "thread", child: "type"},
}

// CheckWireParity compares outbound headers and body against flavor and logs a
// structured warning when unexpected drift is detected.
//
// It checks required top-level body fields, required nested fields when their
// parent objects are present, normalized Anthropic-Beta flags (separating
// intentionally suppressed flags), and required static headers.
//
// Example outbound body missing a nested field:
//
//	{"model":"claude-test","messages":[],"max_tokens":10,"thread":{}}
//
// Result:
//
//	WireParityResult{MissingNestedFields: []string{"thread.type"}}
func CheckWireParity(
	ctx context.Context,
	model string,
	headers http.Header,
	body []byte,
	flavor WireFlavor,
	suppressedBetas []string,
) WireParityResult {
	missingBody, missingNested := checkWireParityBody(ctx, model, body, flavor)
	missingBetas, extraBetas, suppressed := checkWireParityBetas(headers, flavor, suppressedBetas)
	missingHeaders := checkWireParityHeaders(headers, flavor.StaticHeaders)

	result := WireParityResult{
		MissingBodyFields:   missingBody,
		MissingNestedFields: missingNested,
		MissingBetaFlags:    missingBetas,
		ExtraBetaFlags:      extraBetas,
		SuppressedBetaFlags: suppressed,
		MissingHeaders:      missingHeaders,
	}

	if result.HasMismatch() {
		anthropicRequestLog.Logger().WarnContext(
			ctx,
			"anthropic.messages.wire_parity_mismatch",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"model",
			model,
			"slug",
			flavor.Slug,
			"missing_body_fields",
			result.MissingBodyFields,
			"missing_nested_fields",
			result.MissingNestedFields,
			"missing_beta_flags",
			result.MissingBetaFlags,
			"extra_beta_flags",
			result.ExtraBetaFlags,
			"suppressed_beta_flags",
			result.SuppressedBetaFlags,
			"missing_headers",
			result.MissingHeaders,
		)
	}

	return result
}

func checkWireParityBody(
	ctx context.Context,
	model string,
	body []byte,
	flavor WireFlavor,
) ([]string, []string) {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		anthropicRequestLog.Logger().WarnContext(
			ctx,
			"anthropic.messages.body_shape_unparseable",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"model",
			model,
			"err",
			fmt.Errorf("decode outbound body field set: %w", err).Error(),
		)

		return nil, nil
	}

	var missingBody []string

	for _, required := range flavor.BodyFieldsRequired {
		if _, ok := fields[required]; !ok {
			missingBody = append(missingBody, required)
		}
	}

	sort.Strings(missingBody)
	missingNested := checkWireParityNestedFields(fields)

	return missingBody, missingNested
}

func checkWireParityNestedFields(fields map[string]json.RawMessage) []string {
	var missingNested []string

	for _, nestedReq := range anthropicNestedRequiredFields {
		rawParent, ok := fields[nestedReq.parent]
		if !ok {
			continue
		}

		trimmedParent := bytes.TrimSpace(rawParent)
		if len(trimmedParent) == 0 || bytes.Equal(trimmedParent, []byte("null")) {
			continue
		}

		var nested map[string]json.RawMessage
		if err := json.Unmarshal(trimmedParent, &nested); err != nil {
			continue
		}

		if _, present := nested[nestedReq.child]; !present {
			missingNested = append(missingNested, nestedReq.parent+"."+nestedReq.child)
		}
	}

	sort.Strings(missingNested)

	return missingNested
}

func checkWireParityBetas(
	headers http.Header,
	flavor WireFlavor,
	suppressedBetas []string,
) ([]string, []string, []string) {
	expectedBetas := normalizeBetaSlice(flavor.BetaFlags)
	if len(expectedBetas) == 0 && strings.TrimSpace(flavor.AnthropicBeta) != "" {
		expectedBetas = parseBetaHeader(flavor.AnthropicBeta)
	}

	actualBetas := parseBetaHeader(headerValueCaseInsensitive(headers, "Anthropic-Beta"))
	suppressedSet := normalizeBetaSlice(suppressedBetas)

	var (
		missingBetas []string
		extraBetas   []string
		suppressed   []string
	)

	for flag := range expectedBetas {
		if actualBetas[flag] {
			continue
		}

		if suppressedSet[flag] {
			suppressed = append(suppressed, flag)
		} else {
			missingBetas = append(missingBetas, flag)
		}
	}

	for flag := range actualBetas {
		if !expectedBetas[flag] {
			extraBetas = append(extraBetas, flag)
		}
	}

	sort.Strings(missingBetas)
	sort.Strings(extraBetas)
	sort.Strings(suppressed)

	return missingBetas, extraBetas, suppressed
}

func checkWireParityHeaders(headers http.Header, staticHeaders []WireHeader) []string {
	presentHeaders := presentHeaderSet(headers)
	seenMissing := make(map[string]bool)

	var missing []string

	for _, hdr := range staticHeaders {
		name := strings.TrimSpace(hdr.Name)
		if name == "" {
			continue
		}

		lower := strings.ToLower(name)
		if !presentHeaders[lower] && !seenMissing[lower] {
			seenMissing[lower] = true
			missing = append(missing, name)
		}
	}

	sort.Strings(missing)

	return missing
}

func parseBetaHeader(raw string) map[string]bool {
	out := make(map[string]bool)

	for part := range strings.SplitSeq(raw, ",") {
		flag := strings.ToLower(strings.TrimSpace(part))
		if flag != "" {
			out[flag] = true
		}
	}

	return out
}

func normalizeBetaSlice(flags []string) map[string]bool {
	out := make(map[string]bool, len(flags))
	for _, raw := range flags {
		flag := strings.ToLower(strings.TrimSpace(raw))
		if flag != "" {
			out[flag] = true
		}
	}

	return out
}

func presentHeaderSet(headers http.Header) map[string]bool {
	out := make(map[string]bool, len(headers))
	for name, vals := range headers {
		for _, val := range vals {
			if strings.TrimSpace(val) != "" {
				out[strings.ToLower(name)] = true

				break
			}
		}
	}

	return out
}

func headerValueCaseInsensitive(headers http.Header, target string) string {
	if headers == nil {
		return ""
	}

	if val := headers.Get(target); val != "" {
		return val
	}

	lowerTarget := strings.ToLower(target)

	for name, vals := range headers {
		if strings.ToLower(name) == lowerTarget && len(vals) > 0 {
			return strings.Join(vals, ",")
		}
	}

	return ""
}

// applyBillingAttestation substitutes the captured claude-code billing
// attestation (the `cch=<value>` token) into the attribution system
// block in place of the locally-generated placeholder. The attribution
// block is the first system block claude-code sends and the only one
// whose text begins with the billing-header prefix; the substitution is
// a no-op when attestation is empty or the block is absent, so a
// baseline without a captured token keeps today's placeholder. Mutates
// blocks in place because the caller owns the slice for this request.
func applyBillingAttestation(blocks []SystemBlock, attestation string) {
	if attestation == "" {
		return
	}

	for i := range blocks {
		updated := SubstituteBillingAttestation(blocks[i].Text, attestation)
		if updated != blocks[i].Text {
			blocks[i].Text = updated
			return
		}
	}
}

// checkBodyShape validates the marshaled outbound body's top-level field
// set against the learned baseline's required fields and logs a
// wire-shape mismatch when a learned-required field is missing. It is a
// diagnostic, not a gate: the request still goes out so a baseline that
// learned a field Clyde does not yet emit surfaces in the logs rather
// than failing live Cursor traffic. The body field order is governed by
// the [Request] struct field declaration order, which already mirrors
// the learned claude-code field order (model, system, messages,
// max_tokens, stream, then the optional knobs); this check covers field
// presence so emission and the learned shape stay aligned.
func checkBodyShape(ctx context.Context, model string, body []byte, flavor WireFlavor) {
	log := anthropicRequestLog.Logger()
	if len(flavor.BodyFieldsRequired) == 0 {
		return
	}

	// json.RawMessage keeps each value opaque so the decode stays a
	// typed map without materializing a loose map[string]any; only the
	// key set drives the required-field diagnostic.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		log.WarnContext(
			ctx,
			"anthropic.messages.body_shape_unparseable",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"model",
			model,
			"err",
			fmt.Errorf("decode outbound body field set: %w", err).Error(),
		)

		return
	}

	var missing []string

	for _, required := range flavor.BodyFieldsRequired {
		if _, ok := fields[required]; !ok {
			missing = append(missing, required)
		}
	}

	if len(missing) == 0 {
		return
	}

	present := make([]string, 0, len(fields))
	for name := range fields {
		present = append(present, name)
	}

	sort.Strings(present)
	log.WarnContext(
		ctx,
		"anthropic.messages.body_shape_mismatch",
		"concern",
		"adapter.providers.anthropic.request",
		"subcomponent",
		"anthropic",
		"model",
		model,
		"slug",
		flavor.Slug,
		"missing",
		missing,
		"learned_required",
		flavor.BodyFieldsRequired,
		"present",
		present,
	)
}
