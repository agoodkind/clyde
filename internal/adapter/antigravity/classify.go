package antigravity

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"goodkind.io/clyde/internal/adapter/errcontract"
)

type errorReason string

const (
	reasonRateLimit    errorReason = "RATE_LIMIT_EXCEEDED"
	reasonQuota        errorReason = "QUOTA_EXHAUSTED"
	reasonCapacity     errorReason = "MODEL_CAPACITY_EXHAUSTED"
	reasonValidation   errorReason = "VALIDATION_REQUIRED"
	reasonTOSViolation errorReason = "TOS_VIOLATION"

	errorInfoType    = "type.googleapis.com/google.rpc.ErrorInfo"
	retryInfoType    = "type.googleapis.com/google.rpc.RetryInfo"
	quotaFailureType = "type.googleapis.com/google.rpc.QuotaFailure"
)

type classifiedDetails struct {
	reason     errorReason
	quota      *errcontract.QuotaExhaustion
	link       string
	retryDelay time.Duration
	retryable  bool
	terminal   bool
	suspended  bool
}

func classifyDetails(details []errorDetail) classifiedDetails {
	var result classifiedDetails

	var quotaReset time.Duration

	for _, detail := range details {
		switch detail.Type {
		case retryInfoType:
			if result.retryDelay <= 0 {
				result.retryDelay = positiveDuration(detail.RetryDelay)
			}
		case errorInfoType:
			result.applyErrorInfo(detail)
			if quotaReset <= 0 {
				quotaReset = positiveDuration(detail.Metadata.QuotaResetDelay)
			}
		case quotaFailureType:
			for _, violation := range detail.Violations {
				result.terminal = result.terminal || isDailyQuota(violation.QuotaID)
			}
		}
	}

	if result.retryDelay <= 0 {
		result.retryDelay = quotaReset
	}

	return result
}

func (result *classifiedDetails) applyErrorInfo(detail errorDetail) {
	metadata := detail.Metadata
	result.terminal = result.terminal || isDailyQuota(metadata.QuotaID) ||
		isDailyQuota(metadata.QuotaIDSnake)

	switch detail.Reason {
	case reasonRateLimit:
		if result.reason != reasonQuota && result.reason != reasonCapacity {
			result.reason = detail.Reason
		}

		result.retryable = true
	case reasonQuota:
		result.reason = reasonQuota
		result.terminal = true
		result.quota = &errcontract.QuotaExhaustion{ResetsAt: metadata.quotaResetUnix()}
	case reasonCapacity:
		result.reason = reasonCapacity
		result.terminal = true
	case reasonValidation:
		result.reason = detail.Reason
		result.link = validationLink(metadata.ValidationLink)
	case reasonTOSViolation:
		result.reason = detail.Reason
		result.terminal = true
		result.suspended = true
	default:
		if result.reason == "" {
			result.reason = detail.Reason
		}
	}
}

func isAccountSuspendedMessage(status int, message string) bool {
	if status != http.StatusForbidden {
		return false
	}

	lower := strings.ToLower(message)

	return strings.Contains(lower, "violation of terms of service") ||
		strings.Contains(lower, "service has been disabled in this account")
}

func (metadata errorMetadata) quotaResetUnix() *int64 {
	var reset time.Time
	if err := json.Unmarshal(metadata.QuotaResetTimeStamp, &reset); err != nil || reset.IsZero() {
		return nil
	}

	return new(reset.Unix())
}

func isDailyQuota(quotaID string) bool {
	return strings.Contains(strings.ToLower(quotaID), "perday")
}

func positiveDuration(raw string) time.Duration {
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		return 0
	}

	return value
}

func classifyHTTPStatus(status int) errcontract.UpstreamCodeClass {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return errcontract.UpstreamClassAuth
	case status == http.StatusTooManyRequests:
		return errcontract.UpstreamClassRateLimit
	case status >= http.StatusBadRequest && status < http.StatusInternalServerError:
		return errcontract.UpstreamClassInvalidRequest
	case status >= http.StatusInternalServerError && status <= 599:
		return errcontract.UpstreamClassServerError
	default:
		return errcontract.UpstreamClassUnknown
	}
}

func classifySemanticError(
	status int,
	code string,
	message string,
	details classifiedDetails,
) errcontract.UpstreamCodeClass {
	if details.reason == reasonQuota {
		return errcontract.UpstreamClassQuotaExhausted
	}

	if status == http.StatusBadRequest && isContextLengthMessage(message) {
		return errcontract.UpstreamClassContextLengthExceeded
	}

	if (status == http.StatusBadRequest || status == http.StatusNotFound) &&
		isUnsupportedModelMessage(code, message) {
		return errcontract.UpstreamClassModelNotSupported
	}

	if status == http.StatusBadRequest && isPolicyRejectedMessage(code, message) {
		return errcontract.UpstreamClassPolicyRejected
	}

	return classifyHTTPStatus(status)
}

func isContextLengthMessage(message string) bool {
	lowered := strings.ToLower(strings.TrimSpace(message))
	switch {
	case strings.Contains(lowered, "input token count exceeds"):
		return true
	case strings.Contains(lowered, "exceeds the maximum number of tokens"):
		return true
	case strings.Contains(lowered, "maximum context length"):
		return true
	case strings.Contains(lowered, "context length"):
		return true
	default:
		return false
	}
}

func isUnsupportedModelMessage(code, message string) bool {
	lowered := strings.ToLower(strings.TrimSpace(message))
	normalizedCode := strings.ToUpper(strings.TrimSpace(code))
	switch {
	case strings.Contains(lowered, "model is not supported"):
		return true
	case strings.Contains(lowered, "unsupported model"):
		return true
	case strings.Contains(lowered, "unknown model"):
		return true
	case strings.Contains(lowered, "model not found"):
		return true
	case normalizedCode == "NOT_FOUND" && strings.Contains(lowered, "model"):
		return true
	default:
		return false
	}
}

func isPolicyRejectedMessage(code, message string) bool {
	lowered := strings.ToLower(strings.TrimSpace(message))
	normalizedCode := strings.ToUpper(strings.TrimSpace(code))
	switch {
	case strings.Contains(normalizedCode, "SAFETY"),
		strings.Contains(normalizedCode, "PROHIBITED_CONTENT"):
		return true
	case strings.Contains(lowered, "safety policy"):
		return true
	case strings.Contains(lowered, "usage policy"):
		return true
	case strings.Contains(lowered, "prohibited content"):
		return true
	default:
		return false
	}
}
