package mitm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/mitm/capture"
	"goodkind.io/clyde/internal/wireseed"
)

// SeedBuiltinBaselines writes each registered seed into an empty shape corpus
// and builds a baseline for any upstream that does not have one.
func SeedBuiltinBaselines(ctx context.Context, store *capture.Store, seeds []wireseed.Seed) error {
	for _, seed := range seeds {
		if err := seedBuiltinBaseline(ctx, store, seed); err != nil {
			return err
		}
	}

	return nil
}

const builtinSeedProvider = "builtin-seed"

var errUnknownSeedProvider = errors.New("unknown seed provider")

func dropSeedShapesWithLiveModels(shapes []capture.DriftShape) []capture.DriftShape {
	liveModels := map[string]bool{}

	for _, shape := range shapes {
		if shape.Provider != builtinSeedProvider {
			liveModels[shapeModelID(shape)] = true
		}
	}

	kept := make([]capture.DriftShape, 0, len(shapes))
	for _, shape := range shapes {
		if shape.Provider == builtinSeedProvider && liveModels[shapeModelID(shape)] {
			continue
		}

		kept = append(kept, shape)
	}

	return kept
}

func shapeModelID(shape capture.DriftShape) string {
	features, ok := requestFeaturesFromRawRequest(rawRequestFromShape(shape))
	if !ok {
		return ""
	}

	return features.ModelID
}

func seedFailure(ctx context.Context, provider string, err error) error {
	slog.WarnContext(
		ctx,
		"mitm.baseline.builtin_seed_failed",
		"concern",
		"providers.mitm.lifecycle",
		"component",
		"daemon",
		"provider",
		provider,
		"err",
		err,
	)

	return fmt.Errorf("builtin baseline seed for provider %q: %w", provider, err)
}

func seedBuiltinBaseline(ctx context.Context, store *capture.Store, seed wireseed.Seed) error {
	upstream, ok := driftUpstreamForProvider(seed.Provider)
	if !ok {
		return seedFailure(ctx, seed.Provider, errUnknownSeedProvider)
	}

	hasShapes, err := store.HasShapes(ctx, string(upstream))
	if err != nil {
		return seedFailure(ctx, seed.Provider, err)
	}

	if !hasShapes {
		if err := insertSeedShapes(ctx, store, seed, upstream); err != nil {
			return err
		}
	}

	baselineUpdatedAt, err := store.CurrentBaselineUpdatedAt(ctx, string(upstream))
	if err != nil {
		return seedFailure(ctx, seed.Provider, err)
	}

	if baselineUpdatedAt != 0 {
		return nil
	}

	result, err := SeedBaseline(ctx, store, string(upstream), nil, nil)
	if err != nil {
		return seedFailure(ctx, seed.Provider, err)
	}

	slog.InfoContext(
		ctx,
		"mitm.baseline.builtin_seeded",
		"concern",
		"providers.mitm.lifecycle",
		"component",
		"daemon",
		"upstream",
		result.Upstream,
		"flavors",
		result.Flavors,
		"seed_shapes_inserted",
		!hasShapes,
	)

	return nil
}

func insertSeedShapes(
	ctx context.Context,
	store *capture.Store,
	seed wireseed.Seed,
	upstream driftUpstreamName,
) error {
	for _, shape := range seed.Shapes {
		driftShape, err := seedDriftShape(ctx, seed.Provider, upstream, shape)
		if err != nil {
			return err
		}

		if err := store.InsertShape(ctx, driftShape); err != nil {
			return seedFailure(ctx, seed.Provider, err)
		}
	}

	return nil
}

func seedDriftShape(
	ctx context.Context,
	provider string,
	upstream driftUpstreamName,
	shape wireseed.Shape,
) (capture.DriftShape, error) {
	parsed, err := url.Parse(shape.URL)
	if err != nil {
		return capture.DriftShape{}, seedFailure(ctx, provider, err)
	}

	header := http.Header{}

	for _, h := range shape.Headers {
		header.Set(h.Name, h.Value)
	}

	fields := rawCaptureFields{}

	for _, key := range shape.BodyKeys {
		fields[key] = json.RawMessage("null")
	}

	model, err := json.Marshal(shape.Model)
	if err != nil {
		return capture.DriftShape{}, seedFailure(ctx, provider, err)
	}

	fields["model"] = model

	body, err := json.Marshal(fields)
	if err != nil {
		return capture.DriftShape{}, seedFailure(ctx, provider, err)
	}

	input := driftCaptureInput{
		provider:    provider,
		method:      shape.Method,
		path:        parsed.Path,
		upstreamURL: shape.URL,
		header:      header,
		body:        body,
	}

	driftShape := buildDriftShape(input, upstream, nil)
	driftShape.Provider = builtinSeedProvider

	return driftShape, nil
}

// SeedBaselineResult reports the outcome of seeding a wire baseline from the
// capture store's deduped shape corpus.
type SeedBaselineResult struct {
	Upstream string
	Flavors  int
}

// SeedBaseline builds a wire baseline for upstream from the capture store's
// deduped shape corpus and writes it as the current baseline through the
// store. It is the manual escape hatch an operator uses to force a baseline
// from already-captured shapes rather than waiting for the daemon-owned
// refresher. The provider filter is derived from the upstream name. There is
// no external file read.
func SeedBaseline(
	ctx context.Context,
	store *capture.Store,
	upstream string,
	includeUA []string,
	excludeUA []string,
) (SeedBaselineResult, error) {
	empty := SeedBaselineResult{Upstream: "", Flavors: 0}
	upstream = strings.TrimSpace(upstream)
	if upstream == "" {
		return empty, errors.New("baseline seed: upstream is required")
	}

	if store == nil {
		return empty, errors.New("baseline seed: capture store is required")
	}

	startedAt := clock.Now().UTC()
	shapes, err := store.ShapesForUpstream(ctx, upstream)
	if err != nil {
		slog.WarnContext(
			ctx,
			"mitm.seed_baseline.read_shapes_failed",
			"concern",
			"providers.mitm.lifecycle",
			"component",
			"daemon",
			"upstream",
			upstream,
			"err",
			err,
		)

		return empty, fmt.Errorf("baseline seed: read shapes for upstream %q: %w", upstream, err)
	}

	snap, err := ExtractSnapshotFromShapes(
		shapes,
		SnapshotOptions{
			UpstreamName:               upstream,
			UpstreamVersion:            "seed-" + startedAt.Format("20060102T150405"),
			MaxBodyDepth:               0,
			EnumThreshold:              0,
			IncludeUserAgentSubstrings: includeUA,
			ExcludeUserAgentSubstrings: excludeUA,
			RequireBodyKeys:            nil,
			ForbidBodyKeys:             nil,
		},
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"mitm.seed_baseline.extract_failed",
			"concern",
			"providers.mitm.lifecycle",
			"component",
			"daemon",
			"upstream",
			upstream,
			"err",
			err,
		)

		return empty, fmt.Errorf("baseline seed: build snapshot for upstream %q: %w", upstream, err)
	}

	if err := putBaseline(
		ctx,
		store,
		upstream,
		snap,
		DiffReport{Upstream: upstream, MissingFlavors: nil, ExtraFlavors: nil, FlavorReports: nil},
		startedAt,
	); err != nil {
		slog.WarnContext(
			ctx,
			"mitm.seed_baseline.write_failed",
			"concern",
			"providers.mitm.lifecycle",
			"component",
			"daemon",
			"upstream",
			upstream,
			"err",
			err,
		)

		return empty, fmt.Errorf("baseline seed: write baseline for upstream %q: %w", upstream, err)
	}

	return SeedBaselineResult{Upstream: snap.Upstream.Name, Flavors: len(snap.Flavors)}, nil
}
