package mitmcontrib

import (
	"net/http"
	"strings"

	"goodkind.io/clyde/internal/mitm"
)

func extractIdentity(headers http.Header) mitm.IdentityContribution {
	requestID := firstHeader(headers, "x-client-request-id", "x-goog-request-id")

	return mitm.IdentityContribution{
		PreferredRequestID:         requestID,
		PreferredUpstreamRequestID: "",
		SessionID:                  "",
		ConversationID:             "",
		ConversationSource:         "",
		Facet:                      nil,
	}
}

func firstHeader(headers http.Header, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(headers.Get(key)); value != "" {
			return value
		}
	}

	return ""
}
