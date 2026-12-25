package openai

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"goodkind.io/clyde/internal/adapter/errcontract"
	"goodkind.io/clyde/internal/adapter/internal/erroring"
)

// ErrorRenderer renders the OpenAI family error envelope. The Cursor
// BYOK error renderer dispatches on `error.type` plus `error.code`,
// so the constant `invalid_request_error` type is what keeps Cursor
// off its generic rate-limit fallback chrome and on a renderer that
// surfaces our chosen `error.message` verbatim. The renderer takes
// primitive ErrorInfo from the boundary and constructs the
// envelope literal here, in the provider package, so the boundary
// never imports ErrorBody or ErrorResponse.
type ErrorRenderer struct{}

// NewErrorRenderer returns the canonical OpenAI ErrorRenderer.
func NewErrorRenderer() ErrorRenderer { return ErrorRenderer{} }

const invalidRequestType = "invalid_request_error"

const defaultContextLengthExceededMessage = "This model's maximum context length was exceeded. " +
	"Please reduce the length of the messages."

// The OpenAI renderer assigns an error type to each adapter error class.
var openAITypeByClass = map[string]string{
	"auth_failed":               "authentication_error",
	"method_not_allowed":        invalidRequestType,
	"invalid_json":              invalidRequestType,
	"invalid_request":           invalidRequestType,
	"model_not_found":           invalidRequestType,
	"model_not_supported":       invalidRequestType,
	"unsupported_backend":       invalidRequestType,
	"unsupported_content":       invalidRequestType,
	"context_length_exceeded":   invalidRequestType,
	"rate_limited":              "rate_limit_error",
	"upstream_auth_failed":      invalidRequestType,
	"upstream_rate_limited":     invalidRequestType,
	"upstream_quota_exhausted":  invalidRequestType,
	"upstream_policy_rejected":  invalidRequestType,
	"upstream_schema_violation": invalidRequestType,
	"upstream_network_error":    invalidRequestType,
	"upstream_unavailable":      invalidRequestType,
	"upstream_failed":           invalidRequestType,
	"baseline_missing":          invalidRequestType,
	"timeout":                   invalidRequestType,
	"canceled":                  invalidRequestType,
	"internal":                  "internal_error",
}

// openAITypeForClass derives the OpenAI wire `error.type` from the
// boundary's neutral class. Unknown classes resolve to the Cursor-safe
// invalid_request_error default so an unseen class can never escape as
// a server_error or rate_limit_error that triggers Cursor BYOK chrome.
func openAITypeForClass(class string) string {
	if t, ok := openAITypeByClass[strings.TrimSpace(class)]; ok {
		return t
	}

	return invalidRequestType
}

// The OpenAI error code guide documents invalid_request_error for 400,
// rate_limit_error for 429, and service_unavailable_error for 503. The other
// entries match the error class that the official SDKs raise for each
// status.
var documentedTypeByStatus = map[int]string{
	http.StatusBadRequest:          invalidRequestType,
	http.StatusUnauthorized:        "authentication_error",
	http.StatusForbidden:           "permission_error",
	http.StatusNotFound:            invalidRequestType,
	http.StatusMethodNotAllowed:    invalidRequestType,
	http.StatusConflict:            invalidRequestType,
	http.StatusUnprocessableEntity: invalidRequestType,
	http.StatusTooManyRequests:     "rate_limit_error",
	http.StatusServiceUnavailable:  "service_unavailable_error",
}

// An unlisted 5xx status returns server_error. Every other unlisted status
// returns invalid_request_error.
func documentedTypeForStatus(status int) string {
	if envelopeType, ok := documentedTypeByStatus[status]; ok {
		return envelopeType
	}

	if status >= http.StatusInternalServerError {
		return "server_error"
	}

	return invalidRequestType
}

// The documented contract derives error.type from the status. The
// compatibility contract uses an explicit Type first and otherwise derives
// the type from Class.
func envelopeTypeFor(status int, info errcontract.ErrorInfo) string {
	if info.Contract == errcontract.ClientContractCursor {
		return invalidRequestType
	}

	if info.Contract == errcontract.ClientContractDocumented {
		return documentedTypeForStatus(status)
	}

	if info.Type != "" {
		return info.Type
	}

	return openAITypeForClass(info.Class)
}

// Render writes an OpenAI error envelope. Cursor's BYOK error renderer
// dispatches on error.code, and Render copies the envelope type into an
// empty Code. An encoding failure writes a constant fallback envelope.
func (ErrorRenderer) Render(w http.ResponseWriter, code int, info errcontract.ErrorInfo) error {
	envelopeType := envelopeTypeFor(code, info)
	body := ErrorBody{
		Message:  info.Message,
		Type:     envelopeType,
		Code:     info.Code,
		Param:    info.Param,
		Clyde:    info.Diagnostics,
		ResetsAt: nil,
	}
	if info.Contract == errcontract.ClientContractDocumented &&
		code == http.StatusTooManyRequests &&
		info.Quota != nil {
		body.Type = "usage_limit_reached"
		body.Code = "insufficient_quota"
		body.ResetsAt = info.Quota.ResetsAt
	}

	if body.Code == "" {
		body.Code = body.Type
	}

	log := slog.Default()
	payload, err := json.Marshal(ErrorResponse{Error: body})
	if err != nil {
		const fallback = `{"error":{"message":"failed to encode error envelope","type":"internal_error","code":"internal_error"}}`
		writeErr := erroring.WriteJSONStatus(w, http.StatusInternalServerError, []byte(fallback))
		log.Warn(
			"adapter.openai_error_envelope.render_failed",
			"concern",
			"adapter.http.errors",
			"event",
			"marshal_failed",
			"err",
			err.Error(),
		)
		if writeErr != nil {
			return fmt.Errorf("write openai error fallback: %w", writeErr)
		}

		return fmt.Errorf("marshal openai error envelope: %w", err)
	}

	if writeErr := erroring.WriteJSONStatus(w, code, payload); writeErr != nil {
		log.Warn(
			"adapter.openai_error_envelope.render_failed",
			"concern",
			"adapter.http.errors",
			"event",
			"write_failed",
			"err",
			writeErr.Error(),
		)

		return fmt.Errorf("write openai error envelope: %w", writeErr)
	}

	return nil
}

// UpstreamErrorMapper maps every non-2xx upstream to HTTP 400,
// invalid_request_error, and a typed upstream_* code. Cursor BYOK renders
// HTTP 5xx with server_error incorrectly. For HTTP 429 with
// rate_limit_error, Cursor shows generic BYOK text and hides the upstream
// message. The Cursor BYOK listener sends the mapped shape unchanged. On the
// generic OpenAI listener, applyDocumentedShape restores the upstream
// status, and Render derives error.type from that status.
type UpstreamErrorMapper struct{}

// NewUpstreamErrorMapper returns the canonical OpenAI mapper.
func NewUpstreamErrorMapper() UpstreamErrorMapper { return UpstreamErrorMapper{} }

// DecodeUpstreamError reads public error fields.
func (UpstreamErrorMapper) DecodeUpstreamError(body []byte) errcontract.UpstreamDetails {
	var envelope ErrorResponse
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Error.Message == "" {
		return errcontract.UpstreamDetails{
			Message:    strings.TrimSpace(string(body)),
			Code:       "",
			Param:      "",
			RetryAfter: "",
			Quota:      nil,
		}
	}

	return errcontract.UpstreamDetails{
		Message:    envelope.Error.Message,
		Code:       envelope.Error.Code,
		Param:      envelope.Error.Param,
		RetryAfter: "",
		Quota:      nil,
	}
}

// RegisterErrorBoundary plugs the OpenAI family renderer and mapper
// into the adapter's error boundary through the inversion seam in
// errcontract. The boundary file holds no provider import; callers
// invoke this from the composition root so wiring is explicit and
// the family-to-implementation map is owned outside the boundary.
func RegisterErrorBoundary(reg errcontract.BoundaryRegistrar) {
	reg.Register(errcontract.RouteFamilyOpenAI, NewUpstreamErrorMapper(), NewErrorRenderer())
	reg.RegisterStreamErrorRenderer(errcontract.RouteFamilyOpenAI, NewStreamErrorRenderer())
}

// Map classifies an upstream failure into the OpenAI family safe
// shape. Return value is primitive (HTTPStatus + ErrorInfo) so the
// boundary never imports an OpenAI envelope type.
func (UpstreamErrorMapper) Map(
	provider string,
	status int,
	class errcontract.UpstreamCodeClass,
	code string,
	message string,
) errcontract.UpstreamMapping {
	trimmedProvider := strings.TrimSpace(provider)
	trimmedMsg := strings.TrimSpace(message)
	trimmedCode := strings.TrimSpace(code)
	resolvedMessage := trimmedMsg
	if resolvedMessage == "" {
		resolvedMessage = upstreamFallbackMessage(trimmedProvider, status, trimmedCode, trimmedMsg)
	}

	switch class {
	case errcontract.UpstreamClassRateLimit:
		return openAIInvalidRequestMapping("upstream_rate_limited", resolvedMessage)
	case errcontract.UpstreamClassQuotaExhausted:
		return openAIInvalidRequestMapping("upstream_rate_limited", resolvedMessage)
	case errcontract.UpstreamClassAuth:
		return openAIInvalidRequestMapping("upstream_auth_failed", resolvedMessage)
	case errcontract.UpstreamClassContextLengthExceeded:
		contextMessage := resolvedMessage
		if trimmedMsg == "" || strings.EqualFold(trimmedMsg, "context_length_exceeded") {
			contextMessage = defaultContextLengthExceededMessage
		}

		return openAIInvalidRequestMappingWithParam(
			"context_length_exceeded",
			"messages",
			contextMessage,
		)
	case errcontract.UpstreamClassModelNotSupported:
		return openAIInvalidRequestMappingWithParam("model_not_supported", "model", resolvedMessage)
	case errcontract.UpstreamClassPolicyRejected:
		return openAIInvalidRequestMapping("upstream_policy_rejected", resolvedMessage)
	case errcontract.UpstreamClassSchemaViolation:
		return openAIInvalidRequestMapping("upstream_malformed_request", resolvedMessage)
	case errcontract.UpstreamClassNetworkError:
		return openAIInvalidRequestMapping("upstream_network_error", resolvedMessage)
	case errcontract.UpstreamClassInvalidRequest:
		return openAIInvalidRequestMapping("invalid_request", resolvedMessage)
	case errcontract.UpstreamClassServerError:
		return openAIInvalidRequestMapping("upstream_failed", resolvedMessage)
	case errcontract.UpstreamClassUnknown:
		fallthrough
	default:
		folded := upstreamFallbackMessage(trimmedProvider, status, trimmedCode, trimmedMsg)
		return openAIInvalidRequestMapping("upstream_failed", folded)
	}
}

// openAIInvalidRequestMapping returns a Cursor-safe invalid-request
// mapping with the provided code and message. The HTTPStatus is
// pinned to 400 so Cursor BYOK renders error.message verbatim
// instead of falling back to its generic chrome.
func openAIInvalidRequestMapping(code, message string) errcontract.UpstreamMapping {
	return openAIInvalidRequestMappingWithParam(code, "", message)
}

func openAIInvalidRequestMappingWithParam(code, param, message string) errcontract.UpstreamMapping {
	return errcontract.UpstreamMapping{
		HTTPStatus: http.StatusBadRequest,
		Info: errcontract.ErrorInfo{
			Type:           invalidRequestType,
			Class:          "",
			Code:           code,
			Message:        message,
			Param:          param,
			UpstreamStatus: 0,
			Diagnostics:    nil,
			Quota:          nil,
			Contract:       errcontract.ClientContractCompatibility,
			Status:         http.StatusBadRequest,
		},
	}
}

// upstreamFallbackMessage folds every available upstream field into a
// single string so callers that lack an upstream message body still
// surface a useful diagnostic to the chat transcript. Provider is
// passed empty here because the boundary holds the provider name and
// stitches it into adapterError.Provider separately.
func upstreamFallbackMessage(
	provider string,
	upstreamStatus int,
	upstreamCode string,
	upstreamMessage string,
) string {
	parts := []string{}
	if provider != "" {
		parts = append(parts, "provider="+provider)
	}

	if upstreamStatus > 0 {
		parts = append(parts, "upstream_status="+strconv.Itoa(upstreamStatus))
	}

	if upstreamCode != "" {
		parts = append(parts, "upstream_code="+upstreamCode)
	}

	if upstreamMessage != "" {
		parts = append(parts, "upstream_message="+upstreamMessage)
	}

	if len(parts) == 0 {
		return "upstream call failed without diagnostic detail"
	}

	return "upstream call failed: " + strings.Join(parts, " ")
}
