package mitmcontrib

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"goodkind.io/clyde/internal/mitm"
)

const (
	codeAssistDailyHost = "daily-cloudcode-pa.googleapis.com"
	codeAssistProdHost  = "cloudcode-pa.googleapis.com"
	codeAssistUpstream  = "https://" + codeAssistDailyHost
	codeAssistPathStart = "/v1internal:"
	requestIDPrefix     = "agent/"
)

const providerID mitm.ProviderID = mitm.ProviderIDAntigravity

type routeProvider struct{}

var (
	_ mitm.Provider                   = routeProvider{}
	_ mitm.BodyConversationIdentifier = routeProvider{}
)

func (routeProvider) ID() mitm.ProviderID { return providerID }

func (routeProvider) ClassifyConnect(host string) mitm.ConnectClaim {
	if isAntigravityConnectHost(host) {
		return mitm.ConnectClaim{
			Claimed:    true,
			Host:       host,
			ProviderID: providerID,
		}
	}

	return mitm.ConnectClaim{
		Claimed:    false,
		Host:       host,
		ProviderID: providerID,
	}
}

func isAntigravityConnectHost(host string) bool {
	normalized := strings.Trim(strings.ToLower(strings.TrimSpace(host)), ".")
	switch normalized {
	case codeAssistDailyHost, codeAssistProdHost:
		return true
	}

	return false
}

func (routeProvider) ClassifyPlain(path string) mitm.PlainRouteClaim {
	if strings.HasPrefix(path, codeAssistPathStart) {
		return mitm.PlainRouteClaim{
			Claimed:     true,
			Provider:    providerID.String(),
			UpstreamURL: codeAssistUpstream,
		}
	}

	return mitm.PlainRouteClaim{
		Claimed:     false,
		Provider:    "",
		UpstreamURL: "",
	}
}

func (routeProvider) ExtractIdentity(headers http.Header) mitm.IdentityContribution {
	return extractIdentity(headers)
}

type bodySessionEnvelope struct {
	RequestID string `json:"requestId"`
	Request   struct {
		SessionID string `json:"sessionId"`
	} `json:"request"`
}

func (routeProvider) ConversationIDFromBody(exchange mitm.ExchangeDiagnostic) (string, bool) {
	if !strings.HasPrefix(exchange.Path, codeAssistPathStart) {
		return "", false
	}

	trimmed := bytes.TrimSpace(exchange.DecodedRequestBody)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", false
	}

	var envelope bodySessionEnvelope
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return "", false
	}

	if sessionID := strings.TrimSpace(envelope.Request.SessionID); sessionID != "" {
		return sessionID, true
	}

	return conversationIDFromRequestID(envelope.RequestID)
}

func conversationIDFromRequestID(requestID string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(requestID), requestIDPrefix)
	if !ok {
		return "", false
	}

	conversationID, _, found := strings.Cut(rest, "/")
	conversationID = strings.TrimSpace(conversationID)
	if !found || conversationID == "" {
		return "", false
	}

	return conversationID, true
}

func init() {
	mitm.RegisterProvider(routeProvider{})
}
