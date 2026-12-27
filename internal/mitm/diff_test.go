package mitm

import (
	"slices"
	"testing"
)

func TestDiffAdapterSnapshotReportsMissingFieldsAndBetas(t *testing.T) {
	t.Parallel()

	reference := Snapshot{
		Upstream: Upstream{
			Name:        "claude-code",
			Version:     "2.1.123",
			RecordCount: 15,
		},
		Flavors: []FlavorShape{
			{
				Slug:        "claude-code-probe-11111111",
				RecordCount: 2,
				Signature: Signature{
					UserAgent:       "claude-cli/2.1.123 (external, sdk-cli)",
					BetaFingerprint: "oauth-2025-04-20",
					BodyKeys:        []string{"max_tokens", "messages", "model"},
				},
			},
			{
				Slug:        "claude-code-interactive-22222222",
				RecordCount: 13,
				Signature: Signature{
					UserAgent:       "claude-cli/2.1.123 (external, sdk-cli)",
					BetaFingerprint: "claude-code-20250219,interleaved-thinking-2025-05-14,oauth-2025-04-20",
					BodyKeys: []string{
						"data_flow",
						"diagnostics",
						"max_tokens",
						"messages",
						"model",
						"system",
					},
				},
				Headers: []Header{
					{
						Name:           "anthropic-version",
						Classification: HeaderClassConstant,
						Presence:       HeaderPresenceRequired,
						ObservedValues: []string{"2023-06-01"},
					},
					{
						Name:           "x-app",
						Classification: HeaderClassConstant,
						Presence:       HeaderPresenceRequired,
						ObservedValues: []string{"cli"},
					},
				},
				FeatureVectors: []RequestFeatures{
					{ModelID: "claude-opus-4-6"},
				},
			},
		},
	}

	// Adapter flavor has a different hash slug because data_flow and one beta
	// flag are missing from its egress shape.
	adapter := Snapshot{
		Upstream: Upstream{
			Name:        "adapter.anthropic",
			Version:     "2.1.123",
			RecordCount: 4,
		},
		Flavors: []FlavorShape{
			{
				Slug:        "claude-code-interactive-99999999",
				RecordCount: 4,
				Signature: Signature{
					UserAgent:       "claude-cli/2.1.123 (external, sdk-cli)",
					BetaFingerprint: "claude-code-20250219,oauth-2025-04-20",
					BodyKeys: []string{
						"diagnostics",
						"max_tokens",
						"messages",
						"model",
						"system",
					},
				},
				Headers: []Header{
					{
						Name:           "anthropic-version",
						Classification: HeaderClassConstant,
						Presence:       HeaderPresenceRequired,
						ObservedValues: []string{"2023-06-01"},
					},
				},
				FeatureVectors: []RequestFeatures{
					{ModelID: "claude-opus-4-6"},
				},
			},
		},
	}

	report := DiffAdapterSnapshot(reference, adapter)
	if !report.HasDiverged() {
		t.Fatalf("expected adapter snapshot diff to diverge, got clean report")
	}

	if len(report.MissingFlavors) != 0 || len(report.ExtraFlavors) != 0 {
		t.Fatalf(
			"expected fallback flavor match instead of missing/extra flavors, got missing=%v extra=%v",
			report.MissingFlavors,
			report.ExtraFlavors,
		)
	}

	if len(report.FlavorReports) != 1 {
		t.Fatalf("FlavorReports len = %d, want 1", len(report.FlavorReports))
	}

	fr := report.FlavorReports[0]
	if fr.Slug != "claude-code-interactive-99999999" {
		t.Errorf("flavor report slug = %q, want claude-code-interactive-99999999", fr.Slug)
	}

	if !slices.Contains(fr.BodyMissing, "data_flow") {
		t.Errorf("BodyMissing = %v, want data_flow", fr.BodyMissing)
	}

	if fr.BetaFingerprintChange == nil {
		t.Errorf("BetaFingerprintChange = nil, want non-nil beta drift")
	}

	if !slices.Contains(fr.HeaderMissing, "x-app") {
		t.Errorf("HeaderMissing = %v, want x-app", fr.HeaderMissing)
	}
}

func TestDiffAdapterSnapshotPreservesDistinctCandidateSlugsOnFallback(t *testing.T) {
	t.Parallel()

	reference := Snapshot{
		Upstream: Upstream{
			Name:        "upstream-client",
			Version:     "1.0.0",
			RecordCount: 10,
		},
		Flavors: []FlavorShape{
			{
				Slug:        "ref-rich-11111111",
				RecordCount: 10,
				Signature: Signature{
					UserAgent: "client/1.0.0",
					BodyKeys:  []string{"max_tokens", "messages", "model", "system"},
				},
			},
		},
	}

	adapter := Snapshot{
		Upstream: Upstream{
			Name:        "adapter.upstream",
			Version:     "1.0.0",
			RecordCount: 4,
		},
		Flavors: []FlavorShape{
			{
				Slug:        "adapter-variant-aaaaaaaa",
				RecordCount: 2,
				Signature: Signature{
					UserAgent: "client/1.0.0",
					BodyKeys:  []string{"max_tokens", "messages", "model"},
				},
			},
			{
				Slug:        "adapter-variant-bbbbbbbb",
				RecordCount: 2,
				Signature: Signature{
					UserAgent: "client/1.0.0",
					BodyKeys:  []string{"messages", "model"},
				},
			},
		},
	}

	report := DiffAdapterSnapshot(reference, adapter)
	if len(report.FlavorReports) != 2 {
		t.Fatalf("FlavorReports len = %d, want 2", len(report.FlavorReports))
	}

	gotSlugs := []string{report.FlavorReports[0].Slug, report.FlavorReports[1].Slug}
	wantSlugs := []string{"adapter-variant-aaaaaaaa", "adapter-variant-bbbbbbbb"}
	if !slices.Equal(gotSlugs, wantSlugs) {
		t.Fatalf("FlavorReports slugs = %v, want %v", gotSlugs, wantSlugs)
	}
}
