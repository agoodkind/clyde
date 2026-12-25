package mitm

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/config"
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

func TestEffectiveDriftUpstreamsDefaultsAntigravityWhenEnabled(t *testing.T) {
	cfg := config.MITMConfig{
		Providers: []string{"claude", "antigravity"},
		Drift: config.MITMDriftConfig{
			Enabled: true,
			Upstreams: map[string]config.MITMDriftUpstreamCfg{
				"claude-code": {IncludeUA: []string{"claude-cli"}},
			},
		},
	}

	got := effectiveDriftUpstreams(cfg)
	entry, ok := got["antigravity"]
	if !ok {
		t.Fatalf("effectiveDriftUpstreams missing default antigravity entry: %+v", got)
	}

	if !slices.Equal(entry.IncludeUA, []string{"antigravity/cli/"}) {
		t.Fatalf("default antigravity IncludeUA = %v, want [antigravity/cli/]", entry.IncludeUA)
	}

	if !slices.Contains(entry.RequireBodyKeys, "request") ||
		!slices.Contains(entry.RequireBodyKeys, "model") {
		t.Fatalf(
			"default antigravity RequireBodyKeys = %v, want generation envelope keys",
			entry.RequireBodyKeys,
		)
	}

	cfg.Drift.Upstreams["antigravity"] = config.MITMDriftUpstreamCfg{
		IncludeUA: []string{"custom-ua"},
	}

	overridden := effectiveDriftUpstreams(cfg)
	if !slices.Equal(overridden["antigravity"].IncludeUA, []string{"custom-ua"}) {
		t.Fatalf("explicit antigravity upstream was overwritten: %+v", overridden["antigravity"])
	}
}

func TestAntigravityDriftShapeCapturesNestedLabelsAndFeatureMetadata(t *testing.T) {
	body := []byte(
		`{
		"model": "gemini-4-neon-medium",
		"project": "aicode-consumers",
		"userAgent": "antigravity",
		"requestType": "agent",
		"requestId": "agent/conv-1/12345/req-1/1",
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "secret prompt text"}]}],
			"sessionId": "session-1",
			"labels": {
				"cascade_id": "conv-1",
				"root_cascade_id": "conv-1",
				"trajectory_id": "traj-1",
				"last_execution_id": "exec-1",
				"last_step_index": "1",
				"request_id": "traj-1-1",
				"model_enum": "MODEL_PLACEHOLDER_M533",
				"trajectory_source": "CORTEX_TRAJECTORY_SOURCE_CLI",
				"used_claude": "false",
				"used_claude_conservative": "false",
				"used_non_gemini_model": "false"
			}
		}
	}`,
	)

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	headers.Set("Content-Encoding", "gzip")
	headers.Set("X-Aicode-Account-Track", "consumer")
	headers.Set(
		"User-Agent",
		"antigravity/cli/1.6.4 (aidev_client; os_type=darwin; arch=arm64; cl=1051926885; auth_method=consumer)",
	)

	shape := buildDriftShape(
		driftCaptureInput{
			provider:    "gemini",
			method:      http.MethodPost,
			path:        "/v1internal:streamGenerateContent",
			upstreamURL: "https://daily-cloudcode-pa.googleapis.com/v1internal:streamGenerateContent?alt=sse",
			header:      headers,
			body:        body,
		},
		driftUpstreamAntigravity,
		nil,
	)

	if strings.Contains(string(shape.RequestBody), "secret prompt text") {
		t.Fatalf("drift shape leaked prompt text into RequestBody: %s", string(shape.RequestBody))
	}

	store := openTestCaptureStore(t)

	// Simulate a pre-upgrade drift_shapes row with the same fingerprint but
	// without sub_keys or model_enum/trajectory_source, then verify InsertShape
	// upgrades it in place on conflict.
	legacyShape := shape
	legacyShape.RequestBody = []byte(
		`{"mode":"filtered_inline","body_type":"json_object","keys":["model","project","request","requestId","requestType","userAgent"]}`,
	)
	legacyShape.RequestFeatures = []byte(`{"model_id":"gemini-4-neon-medium"}`)
	if err := store.InsertShape(context.Background(), legacyShape); err != nil {
		t.Fatalf("InsertShape(legacy): %v", err)
	}

	if err := store.InsertShape(context.Background(), shape); err != nil {
		t.Fatalf("InsertShape(upgraded): %v", err)
	}

	outcome, err := RefreshBaseline(
		context.Background(),
		store,
		BaselineRefreshOptions{
			Upstream:  "antigravity",
			IncludeUA: []string{"antigravity/cli/"},
			RequireBodyKeys: []string{
				"model",
				"project",
				"request",
				"requestId",
				"requestType",
				"userAgent",
			},
		},
	)
	if err != nil {
		t.Fatalf("RefreshBaseline: %v", err)
	}

	if !outcome.Updated {
		t.Fatalf("RefreshBaseline did not update baseline: %+v", outcome)
	}

	raw, found, err := store.CurrentBaseline(context.Background(), "antigravity")
	if err != nil || !found {
		t.Fatalf("CurrentBaseline(antigravity) = (%v, %v), want found", found, err)
	}

	snap, err := DecodeBaselineSnapshot(raw)
	if err != nil {
		t.Fatalf("DecodeBaselineSnapshot: %v", err)
	}

	if len(snap.Flavors) != 1 {
		t.Fatalf("len(Flavors) = %d, want 1", len(snap.Flavors))
	}

	flavor := snap.Flavors[0]
	if len(flavor.FeatureVectors) != 1 {
		t.Fatalf("FeatureVectors = %+v, want 1 vector", flavor.FeatureVectors)
	}

	vec := flavor.FeatureVectors[0]
	if vec.ModelID != "gemini-4-neon-medium" ||
		vec.ModelEnum != "MODEL_PLACEHOLDER_M533" ||
		vec.TrajectorySource != "CORTEX_TRAJECTORY_SOURCE_CLI" {
		t.Fatalf("FeatureVector = %+v, want model/enum/trajectory_source", vec)
	}

	foundLabels := false

	for _, field := range flavor.Body.Fields {
		if field.Name != "request" {
			continue
		}

		for _, sub := range field.SubFields {
			if sub.Name == "labels" && len(sub.SubFields) > 0 {
				foundLabels = true
			}
		}
	}

	if !foundLabels {
		t.Fatalf(
			"baseline Body.Fields did not record nested request.labels: %+v",
			flavor.Body.Fields,
		)
	}
}
