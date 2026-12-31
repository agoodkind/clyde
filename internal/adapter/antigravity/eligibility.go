package antigravity

import (
	"errors"
	"strings"
)

type ineligibleTier struct {
	ReasonCode    errorReason `json:"reasonCode"`
	ValidationURL string      `json:"validationUrl"`
}

type verificationRequiredError struct {
	link string
}

func (v *verificationRequiredError) Error() string {
	return "Google requires account verification"
}

func (v *verificationRequiredError) VerificationURL() string {
	return v.link
}

var errVerificationURL = errors.New("invalid Google verification link. Restart Antigravity login")

func requireVerification(link string) error {
	target := parseValidationLink(link)
	if target == nil {
		return errVerificationURL
	}

	host := strings.ToLower(target.Host)
	if host != "accounts.google.com" && host != "antigravity.google" {
		return errVerificationURL
	}

	return &verificationRequiredError{link: link}
}

func verificationFromError(body []byte) error {
	payload := decodeErrorStatus(body)
	for i, detail := range payload.Details {
		if detail.Metadata.ValidationLink == "" {
			payload.Details[i].Metadata.ValidationLink = detail.Metadata.ValidationURL
		}
	}

	details := classifyDetails(payload.Details)
	if details.reason != reasonValidation || details.suspended {
		return nil
	}

	return requireVerification(details.link)
}
