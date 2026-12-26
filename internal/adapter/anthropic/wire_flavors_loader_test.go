package anthropic

import (
	"context"
	"errors"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/mitm"
	"goodkind.io/clyde/internal/mitm/capture"
)

// testAncillaryFlavorShape mirrors the captured shape of a claude-cli
// ancillary GET (observed as /mcp-registry/v0/servers in the live
// baseline): a legitimate caller flavor that carries no
// anthropic-version header at all.
func testAncillaryFlavorShape() mitm.FlavorShape {
	return mitm.FlavorShape{
		Slug:        "claude-code-other-10274fff",
		RecordCount: 12,
		Methods:     []string{"GET"},
		Paths:       []string{"/mcp-registry/v0/servers"},
		Signature: mitm.Signature{
			UserAgent: "claude-cli/2.1.170 (external, cli)",
			BodyKeys:  []string{"body_type", "mode"},
		},
		Headers: []mitm.Header{
			{
				Name:           "user-agent",
				Classification: mitm.HeaderClassConstant,
				Presence:       mitm.HeaderPresenceRequired,
				ObservedValues: []string{"claude-cli/2.1.170 (external, cli)"},
				OccurrenceRate: 1.0,
			},
			{
				Name:           "accept",
				Classification: mitm.HeaderClassConstant,
				Presence:       mitm.HeaderPresenceRequired,
				ObservedValues: []string{"application/json, text/plain, */*"},
				OccurrenceRate: 1.0,
			},
		},
	}
}

// seedStoreWithFlavors seeds a capture store baseline holding exactly the given
// flavors, mirroring seedTestWireBaseline.
func seedStoreWithFlavors(t *testing.T, flavors []mitm.FlavorShape) *capture.Store {
	t.Helper()

	return seedBaselineStore(
		t,
		mitm.Snapshot{
			Upstream: mitm.Upstream{
				Name:        "claude-code",
				Version:     "",
				CapturedAt:  "2026-06-09T17:34:00Z",
				RecordCount: 13,
			},
			Flavors: flavors,
		},
	)
}

// TestLoaderSkipsFlavorsMissingIdentityHeaders locks in that an
// incomplete ancillary flavor (no constant anthropic-version) is
// skipped with a warning instead of failing the whole load. Regression
// lock for the 2026-06-09 outage where claude-cli /mcp-registry GETs
// entering the learned baseline turned every adapter egress request
// into a 503 wire_baseline_unavailable.
func TestLoaderSkipsFlavorsMissingIdentityHeaders(t *testing.T) {
	store := seedStoreWithFlavors(
		t,
		[]mitm.FlavorShape{
			testInteractiveFlavorShape(),
			testAncillaryFlavorShape(),
		},
	)

	flavors, err := newWireFlavorsLoader().Load(context.Background(), store)
	if err != nil {
		t.Fatalf("Load: %v (incomplete ancillary flavor must not fail the load)", err)
	}

	if _, ok := flavors["claude-code-other-10274fff"]; ok {
		t.Fatal("incomplete flavor must be skipped, not projected")
	}

	flavor, ok := flavors["claude-code-interactive-17c1f069"]
	if !ok {
		t.Fatal("interactive flavor missing from loaded map")
	}

	if flavor.AnthropicVersion == "" {
		t.Fatalf("interactive flavor AnthropicVersion empty; loaded %q", flavor.Slug)
	}
}

// TestLoaderDropsStaleAttestationHeader locks in that a captured
// x-cc-atis attestation token never reaches StaticHeaders, so it cannot ride
// an outbound request. Clyde cannot mint the token, and a stale one is not
// inert: on claude-fable-5 the upstream answers a request carrying one with a
// thinking block that has a signature and no plaintext, which the stream
// translator then renders as a hidden-thinking placeholder. Measured over five
// paired requests differing only in this header, fable returned 48, 48, 141,
// 4, and 48 plaintext characters without it and 0 every time with it.
func TestLoaderDropsStaleAttestationHeader(t *testing.T) {
	t.Parallel()

	store := seedStoreWithFlavors(t, []mitm.FlavorShape{testInteractiveFlavorShape()})

	flavors, err := newWireFlavorsLoader().Load(context.Background(), store)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	flavor, ok := flavors["claude-code-interactive-17c1f069"]
	if !ok {
		t.Fatal("interactive flavor missing from loaded map")
	}

	unreplayed := []string{
		"x-cc-atis",
		"x-claude-code-request-class",
		"x-claude-code-context-compacted",
	}

	for _, header := range flavor.StaticHeaders {
		for _, name := range unreplayed {
			if strings.EqualFold(header.Name, name) {
				t.Fatalf("header %q replayed with value %q", name, header.Value)
			}
		}

		if header.Value == testStaleAttestationToken {
			t.Fatalf("attestation token leaked onto header %q", header.Name)
		}
	}

	if !hasStaticHeader(flavor, "X-App", "cli") {
		t.Fatalf("expected X-App in StaticHeaders; got %+v", flavor.StaticHeaders)
	}

	if !hasStaticHeader(flavor, "X-Stainless-Os", "MacOS") {
		t.Fatalf("expected X-Stainless-Os in StaticHeaders; got %+v", flavor.StaticHeaders)
	}
}

func hasStaticHeader(flavor WireFlavor, name, value string) bool {
	for _, header := range flavor.StaticHeaders {
		if strings.EqualFold(header.Name, name) && header.Value == value {
			return true
		}
	}

	return false
}

func TestLoaderProjectsFeatureVectors(t *testing.T) {
	shape := testInteractiveFlavorShape()
	shape.FeatureVectors = []mitm.RequestFeatures{
		{ModelID: "claude-opus-4-20250514"},
		{ModelID: "claude-haiku-3-5-20241022"},
	}
	store := seedStoreWithFlavors(t, []mitm.FlavorShape{shape})

	flavors, err := newWireFlavorsLoader().Load(context.Background(), store)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	selection, err := selectInteractiveFlavor(
		flavors,
		WireFlavorFeatureVector{ModelID: "claude-opus-4-20250514"},
		nil,
	)
	if err != nil {
		t.Fatalf("selectInteractiveFlavor: %v", err)
	}

	flavor := selection.flavor
	if len(flavor.FeatureVectors) != 2 {
		t.Fatalf("FeatureVectors len = %d, want 2", len(flavor.FeatureVectors))
	}

	if got := flavor.FeatureVectors[0].ModelID; got != "claude-opus-4-20250514" {
		t.Fatalf("FeatureVectors[0].ModelID = %q", got)
	}

	if got := flavor.FeatureVectors[1].ModelID; got != "claude-haiku-3-5-20241022" {
		t.Fatalf("FeatureVectors[1].ModelID = %q", got)
	}
}

func TestSelectInteractiveFlavorUsesConfiguredWireProfile(t *testing.T) {
	flavors := map[string]WireFlavor{
		"claude-code-interactive-default": {
			Slug: "claude-code-interactive-default",
			FeatureVectors: []WireFlavorFeatureVector{
				{
					ModelID: "claude-requested",
				},
			},
		},
		"learned-exact": {
			Slug: "learned-exact",
		},
	}

	selection, err := selectInteractiveFlavor(
		flavors,
		WireFlavorFeatureVector{
			ModelID:     "claude-requested",
			WireProfile: "learned-exact",
		},
		nil,
	)
	if err != nil {
		t.Fatalf("selectInteractiveFlavor: %v", err)
	}

	if selection.flavor.Slug != "learned-exact" {
		t.Fatalf("flavor = %q, want exact configured profile", selection.flavor.Slug)
	}
}

func TestSelectInteractiveFlavorRejectsMissingConfiguredWireProfile(t *testing.T) {
	flavors := map[string]WireFlavor{
		"claude-code-interactive-default": {
			Slug: "claude-code-interactive-default",
			FeatureVectors: []WireFlavorFeatureVector{
				{
					ModelID: "claude-requested",
				},
			},
		},
	}

	_, err := selectInteractiveFlavor(
		flavors,
		WireFlavorFeatureVector{
			ModelID:     "claude-requested",
			WireProfile: "learned-missing",
		},
		nil,
	)
	if !errors.Is(err, ErrFlavorUnseeded) {
		t.Fatalf("error = %v, want ErrFlavorUnseeded", err)
	}

	if !strings.Contains(err.Error(), "learned-missing") {
		t.Fatalf("error = %q, want missing wire profile", err)
	}
}

func TestLoaderProjectsMissingFeatureVectorsAsZeroValue(t *testing.T) {
	store := seedStoreWithFlavors(t, []mitm.FlavorShape{testInteractiveFlavorShape()})

	flavors, err := newWireFlavorsLoader().Load(context.Background(), store)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	flavor, ok := flavors["claude-code-interactive-17c1f069"]
	if !ok {
		t.Fatal("interactive flavor missing from loaded map")
	}

	if flavor.FeatureVectors != nil {
		t.Fatalf("FeatureVectors = %#v, want nil zero value", flavor.FeatureVectors)
	}
}

// TestLoaderRejectsBaselineWithNoUsableFlavor locks in that a baseline
// where every flavor is incomplete still fails with ErrBaselineInvalid:
// the skip is per-flavor tolerance, not a silent empty-identity path.
func TestLoaderRejectsBaselineWithNoUsableFlavor(t *testing.T) {
	store := seedStoreWithFlavors(t, []mitm.FlavorShape{testAncillaryFlavorShape()})

	_, err := newWireFlavorsLoader().Load(context.Background(), store)
	if !errors.Is(err, ErrBaselineInvalid) {
		t.Fatalf("Load err = %v, want ErrBaselineInvalid", err)
	}
}

// TestLoaderMissingBaselineReturnsSentinel locks in that an empty store (no
// baseline row) yields ErrBaselineMissing so the adapter can map it to a 503.
func TestLoaderMissingBaselineReturnsSentinel(t *testing.T) {
	captureDir := t.TempDir()
	store, err := capture.Open(
		context.Background(),
		capture.Config{Dir: captureDir},
		nil,
	)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	if err := store.StartWriter(context.Background()); err != nil {
		t.Fatalf("start capture writer: %v", err)
	}

	t.Cleanup(func() { _ = store.Close(context.Background(), "test cleanup") })

	if _, err := newWireFlavorsLoader().Load(context.Background(), store); !errors.Is(
		err,
		ErrBaselineMissing,
	) {
		t.Fatalf("Load err = %v, want ErrBaselineMissing", err)
	}
}

func borrowTestFlavors() map[string]WireFlavor {
	return map[string]WireFlavor{
		"claude-code-interactive-b-sonnet": {
			Slug:           "claude-code-interactive-b-sonnet",
			FeatureVectors: []WireFlavorFeatureVector{{ModelID: "claude-sonnet-5-5"}},
		},
		"claude-code-interactive-a-fable": {
			Slug:           "claude-code-interactive-a-fable",
			FeatureVectors: []WireFlavorFeatureVector{{ModelID: "claude-fable-5-2"}},
		},
		"learned-other": {
			Slug:           "learned-other",
			FeatureVectors: []WireFlavorFeatureVector{{ModelID: "claude-opus-4-7"}},
		},
	}
}

func borrowTestLines() map[string]string {
	return map[string]string{
		"claude-sonnet-5":   "sonnet",
		"claude-sonnet-5-5": "sonnet",
		"claude-fable-5-2":  "fable",
		"claude-opus-4-7":   "opus",
	}
}

func TestSelectInteractiveFlavorKeepsExactModelMatch(t *testing.T) {
	selection, err := selectInteractiveFlavor(
		borrowTestFlavors(),
		WireFlavorFeatureVector{ModelID: "claude-sonnet-5-5"},
		borrowTestLines(),
	)
	if err != nil {
		t.Fatalf("selectInteractiveFlavor: %v", err)
	}

	if selection.slug != "claude-code-interactive-b-sonnet" ||
		selection.step != flavorStepExactModel {
		t.Fatalf("selection = %q step %d, want exact sonnet flavor", selection.slug, selection.step)
	}
}

func TestSelectInteractiveFlavorBorrowsSameLineFlavor(t *testing.T) {
	selection, err := selectInteractiveFlavor(
		borrowTestFlavors(),
		WireFlavorFeatureVector{ModelID: "claude-sonnet-5"},
		borrowTestLines(),
	)
	if err != nil {
		t.Fatalf("selectInteractiveFlavor: %v", err)
	}

	if selection.slug != "claude-code-interactive-b-sonnet" ||
		selection.sourceModel != "claude-sonnet-5-5" ||
		selection.step != flavorStepSameLine {
		t.Fatalf(
			"selection = %q from %q step %d, want sonnet line borrow",
			selection.slug,
			selection.sourceModel,
			selection.step,
		)
	}
}

func TestSelectInteractiveFlavorBorrowsSmallestInteractiveSlug(t *testing.T) {
	selection, err := selectInteractiveFlavor(
		borrowTestFlavors(),
		WireFlavorFeatureVector{ModelID: "claude-opus-4-7"},
		borrowTestLines(),
	)
	if err != nil {
		t.Fatalf("selectInteractiveFlavor: %v", err)
	}

	if selection.slug != "claude-code-interactive-a-fable" ||
		selection.step != flavorStepAnyInteractive {
		t.Fatalf(
			"selection = %q step %d, want smallest interactive slug",
			selection.slug,
			selection.step,
		)
	}
}

func TestSelectInteractiveFlavorRejectsBaselineWithoutInteractiveFlavor(t *testing.T) {
	_, err := selectInteractiveFlavor(
		map[string]WireFlavor{"learned-other": {Slug: "learned-other"}},
		WireFlavorFeatureVector{ModelID: "claude-opus-4-7"},
		borrowTestLines(),
	)
	if !errors.Is(err, ErrBaselineInvalid) {
		t.Fatalf("error = %v, want ErrBaselineInvalid", err)
	}
}

func TestSelectInteractiveFlavorPrefersNewestCLIVersionAndHighestRecordCount(t *testing.T) {
	t.Parallel()

	const modelID = "claude-opus-4-7"
	flavors := map[string]WireFlavor{
		"claude-code-interactive-aaa": {
			Slug:        "claude-code-interactive-aaa",
			CLIVersion:  "2.1.348",
			RecordCount: 100,
			FeatureVectors: []WireFlavorFeatureVector{
				{ModelID: modelID},
			},
		},
		"claude-code-interactive-bbb": {
			Slug:        "claude-code-interactive-bbb",
			CLIVersion:  "2.1.358",
			RecordCount: 10,
			FeatureVectors: []WireFlavorFeatureVector{
				{ModelID: modelID},
			},
		},
		"claude-code-interactive-ccc": {
			Slug:        "claude-code-interactive-ccc",
			CLIVersion:  "2.1.358",
			RecordCount: 50,
			FeatureVectors: []WireFlavorFeatureVector{
				{ModelID: modelID},
			},
		},
	}

	selection, err := selectInteractiveFlavor(
		flavors,
		WireFlavorFeatureVector{ModelID: modelID},
		nil,
	)
	if err != nil {
		t.Fatalf("selectInteractiveFlavor: %v", err)
	}

	if selection.slug != "claude-code-interactive-ccc" {
		t.Fatalf("selection.slug = %q, want claude-code-interactive-ccc", selection.slug)
	}
}

func TestSelectInteractiveFlavorMatchesFeatureVector(t *testing.T) {
	t.Parallel()

	const modelID = "claude-opus-4-7"
	flavors := map[string]WireFlavor{
		"claude-code-interactive-tools-thinking": {
			Slug:        "claude-code-interactive-tools-thinking",
			CLIVersion:  "2.1.358",
			RecordCount: 25,
			FeatureVectors: []WireFlavorFeatureVector{
				{
					ModelID:     modelID,
					HasTools:    true,
					HasThinking: true,
				},
			},
		},
		"claude-code-interactive-plain": {
			Slug:        "claude-code-interactive-plain",
			CLIVersion:  "2.1.358",
			RecordCount: 25,
			FeatureVectors: []WireFlavorFeatureVector{
				{
					ModelID:     modelID,
					HasTools:    false,
					HasThinking: false,
				},
			},
		},
	}

	toolsThinkingSelection, err := selectInteractiveFlavor(
		flavors,
		WireFlavorFeatureVector{
			ModelID:     modelID,
			HasTools:    true,
			HasThinking: true,
		},
		nil,
	)
	if err != nil {
		t.Fatalf("selectInteractiveFlavor (tools+thinking): %v", err)
	}

	if toolsThinkingSelection.slug != "claude-code-interactive-tools-thinking" {
		t.Fatalf(
			"tools+thinking selection = %q, want claude-code-interactive-tools-thinking",
			toolsThinkingSelection.slug,
		)
	}

	plainSelection, err := selectInteractiveFlavor(
		flavors,
		WireFlavorFeatureVector{
			ModelID:     modelID,
			HasTools:    false,
			HasThinking: false,
		},
		nil,
	)
	if err != nil {
		t.Fatalf("selectInteractiveFlavor (plain): %v", err)
	}

	if plainSelection.slug != "claude-code-interactive-plain" {
		t.Fatalf("plain selection = %q, want claude-code-interactive-plain", plainSelection.slug)
	}
}

func TestLoaderProjectsVersionRecordCountAndInferredFeatures(t *testing.T) {
	t.Parallel()

	shape := testInteractiveFlavorShape()
	shape.RecordCount = 42
	shape.Signature.BodyKeys = append(
		shape.Signature.BodyKeys,
		"tools",
		"thinking",
		"output_config",
		"thread",
	)
	shape.FeatureVectors = []mitm.RequestFeatures{
		{ModelID: "claude-opus-4-7"},
	}

	store := seedStoreWithFlavors(t, []mitm.FlavorShape{shape})
	flavors, err := newWireFlavorsLoader().Load(context.Background(), store)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	flavor, ok := flavors[shape.Slug]
	if !ok {
		t.Fatalf("flavor %q missing", shape.Slug)
	}

	if flavor.RecordCount != 42 {
		t.Fatalf("RecordCount = %d, want 42", flavor.RecordCount)
	}

	if flavor.CLIVersion != "2.1.123" {
		t.Fatalf("CLIVersion = %q, want 2.1.123", flavor.CLIVersion)
	}

	if len(flavor.FeatureVectors) != 1 {
		t.Fatalf("FeatureVectors len = %d, want 1", len(flavor.FeatureVectors))
	}

	got := flavor.FeatureVectors[0]
	want := WireFlavorFeatureVector{
		ModelID:              "claude-opus-4-7",
		RequestClass:         "main",
		IsThreadContinuation: true,
		HasTools:             true,
		HasThinking:          true,
		HasStructuredOutput:  true,
		IsSubagent:           false,
	}
	if got != want {
		t.Fatalf("FeatureVectors[0] = %+v, want %+v", got, want)
	}
}
