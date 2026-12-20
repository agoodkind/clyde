package mitm

import (
	"context"
	"net/http"
	"testing"

	"goodkind.io/clyde/internal/wireseed"
)

func TestAntigravityDriftUpstreamAndBuiltinSeed(t *testing.T) {
	upstream, ok := driftUpstreamForProvider("gemini")
	if !ok || upstream != driftUpstreamAntigravity {
		t.Fatalf(
			"driftUpstreamForProvider(gemini) = (%q, %v), want (%q, true)",
			upstream,
			ok,
			driftUpstreamAntigravity,
		)
	}

	upstream, ok = driftUpstreamForProvider("antigravity")
	if !ok || upstream != driftUpstreamAntigravity {
		t.Fatalf(
			"driftUpstreamForProvider(antigravity) = (%q, %v), want (%q, true)",
			upstream,
			ok,
			driftUpstreamAntigravity,
		)
	}

	if got := ProviderForUpstream("antigravity"); got != "gemini" {
		t.Fatalf("ProviderForUpstream(antigravity) = %q, want gemini", got)
	}

	store := openTestCaptureStore(t)
	seed := wireseed.Seed{
		Provider: "gemini",
		Shapes: []wireseed.Shape{
			{
				Method: http.MethodPost,
				URL:    "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse",
				Headers: []wireseed.Header{
					{
						Name:  "User-Agent",
						Value: "antigravity/hub/2.42.0 (aidev_client; os_type=darwin; arch=arm64)",
					},
					{Name: "X-Goog-Api-Client", Value: "gl-go/1.26.2"},
				},
				BodyKeys: []string{
					"model",
					"project",
					"request",
					"requestId",
					"requestType",
					"userAgent",
				},
				Model: "gemini-helium-high",
			},
		},
	}

	if err := SeedBuiltinBaselines(context.Background(), store, []wireseed.Seed{seed}); err != nil {
		t.Fatalf("SeedBuiltinBaselines: %v", err)
	}

	raw, found, err := store.CurrentBaseline(context.Background(), "antigravity")
	if err != nil || !found {
		t.Fatalf("CurrentBaseline(antigravity) = (%v, %v), want found", found, err)
	}

	snap, err := DecodeBaselineSnapshot(raw)
	if err != nil {
		t.Fatalf("DecodeBaselineSnapshot: %v", err)
	}

	if snap.Upstream.Name != "antigravity" || len(snap.Flavors) == 0 {
		t.Fatalf("snapshot = %+v, want antigravity with flavors", snap)
	}
}
