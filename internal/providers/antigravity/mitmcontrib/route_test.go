package mitmcontrib

import (
	"testing"

	"goodkind.io/clyde/internal/mitm"
)

func TestRouteProviderClaimsCodeAssistHosts(t *testing.T) {
	provider := routeProvider{}

	for _, host := range []string{
		"daily-cloudcode-pa.googleapis.com",
		"cloudcode-pa.googleapis.com",
		"DAILY-CLOUDCODE-PA.GOOGLEAPIS.COM.",
	} {
		claim := provider.ClassifyConnect(host)
		if !claim.Claimed || claim.ProviderID != mitm.ProviderIDAntigravity {
			t.Errorf("ClassifyConnect(%q) = %+v, want claimed antigravity", host, claim)
		}
	}

	unclaimed := provider.ClassifyConnect("api.openai.com")
	if unclaimed.Claimed {
		t.Errorf("ClassifyConnect(api.openai.com) = %+v, want unclaimed", unclaimed)
	}
}

func TestRouteProviderClaimsCodeAssistPlainPath(t *testing.T) {
	provider := routeProvider{}

	claim := provider.ClassifyPlain("/v1internal:streamGenerateContent")
	if !claim.Claimed || claim.Provider != "gemini" || claim.UpstreamURL != codeAssistUpstream {
		t.Errorf("ClassifyPlain = %+v, want claimed gemini upstream", claim)
	}

	unclaimed := provider.ClassifyPlain("/v1/messages")
	if unclaimed.Claimed {
		t.Errorf("ClassifyPlain(/v1/messages) = %+v, want unclaimed", unclaimed)
	}
}

func TestConversationIDFromBodyExtractsSessionOrRequestID(t *testing.T) {
	provider := routeProvider{}

	sessionID, ok := provider.ConversationIDFromBody(mitm.ExchangeDiagnostic{
		Path: "/v1internal:streamGenerateContent",
		DecodedRequestBody: []byte(
			`{"requestId":"agent/conv-2/100/u/0","request":{"sessionId":"sess-1"}}`,
		),
	})
	if !ok || sessionID != "sess-1" {
		t.Fatalf("ConversationIDFromBody(sessionId) = (%q, %v), want (sess-1, true)", sessionID, ok)
	}

	fallbackID, ok := provider.ConversationIDFromBody(mitm.ExchangeDiagnostic{
		Path:               "/v1internal:streamGenerateContent",
		DecodedRequestBody: []byte(`{"requestId":"agent/conv-2/100/u/0","request":{}}`),
	})
	if !ok || fallbackID != "conv-2" {
		t.Fatalf(
			"ConversationIDFromBody(requestId) = (%q, %v), want (conv-2, true)",
			fallbackID,
			ok,
		)
	}

	if _, ok := provider.ConversationIDFromBody(mitm.ExchangeDiagnostic{
		Path:               "/v1/messages",
		DecodedRequestBody: []byte(`{"request":{"sessionId":"sess-1"}}`),
	}); ok {
		t.Fatal("ConversationIDFromBody matched non-Code-Assist path")
	}
}
