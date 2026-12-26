package codex

import (
	"context"
	"net/http"
	"testing"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/reorienttag"
	"goodkind.io/gklog/correlation"
)

func TestNativeCodexResponsesRequestCarriesIngressCorrelation(t *testing.T) {
	correlationContext := correlation.Context{
		TraceID:            "0123456789abcdef0123456789abcdef",
		SpanID:             "0123456789abcdef",
		ParentSpanID:       "fedcba9876543210",
		RequestID:          "req-native",
		IdentityAttributes: nil,
	}
	var resolved resolver.ResolvedRequest
	resolved.RequestID = correlationContext.RequestID
	resolved.Correlation = correlationContext
	resolved.Responses = new(openai.ResponsesRequest)
	raw := nativeRequest(provider.NativeRequest{Resolved: &resolved})
	if raw.RequestID != "req-native" ||
		raw.Correlation.TraceID != correlationContext.TraceID ||
		raw.Correlation.SpanID != correlationContext.SpanID {
		t.Fatalf("raw=%+v", raw)
	}
}

func TestNativeCodexResponsesCompactionV2RecoveryReleasesWhenOpenFails(t *testing.T) {
	registry := NewRawResponsesCompactionV2Registry(nil)
	if !registry.Arm(
		"native-session",
		"cipher",
		reorienttag.WrapInjection("recovered transcript", ""),
	) {
		t.Fatal("arm registry")
	}

	body := []byte(
		`{"model":"gpt-native","input":[{"type":"compaction","encrypted_content":"cipher"}]}`,
	)
	raw := RawResponsesRequest{
		Body: body,
		Header: http.Header{
			CodexTurnMetadataHeader: {testRecoveryMetadata},
		},
	}
	var backend TrackedProvider
	backend.Recovery = registry
	backend.Splitter = func() CompactionSplitter { return nil }
	backend.TrackNative = func(ctx context.Context, _ string) (context.Context, func(string)) {
		return ctx, func(
			string,
		) {
		}
	}
	var resolved resolver.ResolvedRequest
	resolved.Model = "gpt-native"
	resolved.Responses = &openai.ResponsesRequest{Model: resolved.Model}
	request := provider.NativeRequest{
		Wire:     body,
		Decoded:  body,
		Resolved: &resolved,
		Header:   raw.Header,
	}
	err := backend.ServeNativeResponses(
		t.Context(),
		request,
		func(provider.NativeResponse) bool {
			t.Fatal("attempted to deliver a response after an open failure")

			return false
		},
	)
	if err == nil {
		t.Fatal("expected the missing provider to fail")
	}

	_, nextRecovery, changed := InjectRawResponsesCompactionV2Recovery(raw, registry)
	if !changed || nextRecovery == nil {
		t.Fatal("missing provider left recovery leased")
	}
}

const testRecoveryMetadata = `{"session_id":"native-session","thread_source":"user","sandbox":"none","request_kind":"turn","compaction":{"phase":"final_answer"}}`
