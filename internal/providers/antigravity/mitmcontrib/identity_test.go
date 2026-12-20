package mitmcontrib

import (
	"net/http"
	"testing"
)

func TestExtractIdentityReadsRequestIDHeaders(t *testing.T) {
	headers := make(http.Header)
	headers.Set("X-Goog-Request-Id", "goog-req-1")

	contrib := extractIdentity(headers)
	if contrib.PreferredRequestID != "goog-req-1" {
		t.Fatalf("PreferredRequestID = %q, want goog-req-1", contrib.PreferredRequestID)
	}

	headers.Set("X-Client-Request-Id", "client-req-1")
	contrib = extractIdentity(headers)
	if contrib.PreferredRequestID != "client-req-1" {
		t.Fatalf("PreferredRequestID = %q, want client-req-1", contrib.PreferredRequestID)
	}
}
