package antigravity

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"goodkind.io/clyde/internal/adapter/errcontract"
	"goodkind.io/clyde/internal/clock"
)

// UpstreamError records the status, classification, and retry instructions
// from an Antigravity HTTP error.
type UpstreamError struct {
	Status     int
	Code       string
	Message    string
	Class      errcontract.UpstreamCodeClass
	Retryable  bool
	RetryAfter time.Duration
	Quota      *errcontract.QuotaExhaustion
	Suspended  bool
}

// AccountSuspended reports whether Code Assist rejected the account as
// disabled or suspended for a Terms of Service violation.
//
// Results:
//   - suspended: true when the account must be quarantined from retries.
func (upstream *UpstreamError) AccountSuspended() bool {
	return upstream != nil && upstream.Suspended
}

// Error returns the upstream HTTP status and sanitized error message.
//
// Validation errors can include an HTTPS account validation link.
//
// Results:
//   - message: formatted as "antigravity HTTP <status>: <message>".
func (upstream *UpstreamError) Error() string {
	return fmt.Sprintf("antigravity HTTP %d: %s", upstream.Status, upstream.Message)
}

type errorEnvelope struct {
	Error errorStatus `json:"error"`
}

type errorStatus struct {
	Code    int           `json:"code"`
	Message string        `json:"message"`
	Status  string        `json:"status"`
	Details []errorDetail `json:"details"`
}

type errorDetail struct {
	Type       string           `json:"@type"`
	Reason     errorReason      `json:"reason"`
	RetryDelay string           `json:"retryDelay"`
	Metadata   errorMetadata    `json:"metadata"`
	Violations []quotaViolation `json:"violations"`
}

type errorMetadata struct {
	// A malformed reset timestamp must not invalidate the quota error.
	QuotaResetTimeStamp json.RawMessage `json:"quotaResetTimeStamp"`
	QuotaResetDelay     string          `json:"quotaResetDelay"`
	QuotaID             string          `json:"quotaId"`
	QuotaIDSnake        string          `json:"quota_id"`
	ValidationLink      string          `json:"validation_link"`
	ValidationURL       string          `json:"validation_url"`
}

type quotaViolation struct {
	QuotaID string `json:"quotaId"`
}

// ParseUpstreamError decodes an Antigravity HTTP error envelope.
//
// Malformed or empty bodies fall back to the HTTP status text without
// echoing raw upstream bytes into the returned error.
//
// Results:
//   - upstream error: status, error class, retryable flag, and retry delay.
func ParseUpstreamError(status int, body []byte) *UpstreamError {
	return classifyUpstreamError(status, decodeErrorStatus(body))
}

func decodeErrorStatus(body []byte) errorStatus {
	var envelope errorEnvelope

	if err := json.Unmarshal(body, &envelope); err != nil {
		envelope = errorEnvelope{Error: errorStatus{Code: 0, Message: "", Status: "", Details: nil}}
	}

	return envelope.Error
}

func classifyUpstreamError(status int, payload errorStatus) *UpstreamError {
	if status == 0 {
		status = payload.Code
	}

	code := strings.TrimSpace(payload.Status)
	message := strings.TrimSpace(payload.Message)
	if message == "" {
		message = http.StatusText(status)
	}

	details := classifyDetails(payload.Details)
	if details.reason != "" {
		code = string(details.reason)
	}

	if status == http.StatusForbidden && details.link != "" {
		message += " Validate the Antigravity account at " + details.link
	}

	class := classifySemanticError(status, code, message, details)
	suspended := details.suspended || isAccountSuspendedMessage(status, message)
	// Google can omit ErrorInfo on a temporary rate limit.
	retryRateLimit := class == errcontract.UpstreamClassRateLimit &&
		(details.retryable || code == "" || code == "RESOURCE_EXHAUSTED")

	return &UpstreamError{
		Status:  status,
		Code:    code,
		Message: message,
		Class:   class,
		Retryable: !details.terminal && !suspended &&
			(class == errcontract.UpstreamClassServerError || retryRateLimit),
		RetryAfter: details.retryDelay,
		Quota:      details.quota,
		Suspended:  suspended,
	}
}

// ParseUpstreamErrorWithHeaders decodes an Antigravity HTTP error envelope
// and falls back to the HTTP Retry-After header when the JSON body omits a
// positive retry delay.
//
// Results:
//   - upstream error: status, error class, retryable flag, and retry delay.
func ParseUpstreamErrorWithHeaders(
	status int,
	body []byte,
	headers http.Header,
) *UpstreamError {
	upstream := ParseUpstreamError(status, body)
	if upstream.RetryAfter <= 0 {
		upstream.RetryAfter = parseRetryAfterHeader(headers, clock.Now())
	}

	return upstream
}

func parseRetryAfterHeader(headers http.Header, now time.Time) time.Duration {
	if headers == nil {
		return 0
	}

	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if raw == "" {
		return 0
	}

	if seconds, err := strconv.Atoi(raw); err == nil {
		if seconds > 0 {
			return time.Duration(seconds) * time.Second
		}

		return 0
	}

	parsed, err := http.ParseTime(raw)
	if err != nil {
		return 0
	}

	delay := parsed.Sub(now)
	if delay <= 0 {
		return 0
	}

	return delay
}

func validationLink(raw string) string {
	if parseValidationLink(raw) == nil {
		return ""
	}

	return raw
}

func parseValidationLink(raw string) *url.URL {
	link, err := url.Parse(raw)
	if err != nil || link.Scheme != "https" || link.Hostname() == "" || link.User != nil {
		return nil
	}

	return link
}
