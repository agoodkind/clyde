package mitm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/mitm/capture"
)

// baselineDiffCategory is the typed bucket one flattened baseline difference
// belongs to. Every [capture.BaselineDiff] row carries one of these, so the
// difference matrix stays a closed, queryable set rather than free-form text.
type baselineDiffCategory string

const (
	baselineDiffHeaderMissing      baselineDiffCategory = "header_missing"
	baselineDiffHeaderExtra        baselineDiffCategory = "header_extra"
	baselineDiffHeaderClassChanged baselineDiffCategory = "header_class_changed"
	baselineDiffHeaderValuesDiff   baselineDiffCategory = "header_values_diff"
	baselineDiffBodyMissing        baselineDiffCategory = "body_missing"
	baselineDiffBodyExtra          baselineDiffCategory = "body_extra"
	baselineDiffBetaFingerprint    baselineDiffCategory = "beta_fingerprint"
	baselineDiffUserAgent          baselineDiffCategory = "user_agent"
	baselineDiffFlavorMissing      baselineDiffCategory = "flavor_missing"
	baselineDiffFlavorExtra        baselineDiffCategory = "flavor_extra"
)

// BaselineRefreshOptions configures one upstream's baseline refresh from the
// capture store's deduped shape corpus. The keep filters scope which captured
// caller flavor the candidate snapshot is built from.
type BaselineRefreshOptions struct {
	Upstream        string
	IncludeUA       []string
	ExcludeUA       []string
	RequireBodyKeys []string
	ForbidBodyKeys  []string
	Log             *slog.Logger
}

// BaselineRefreshOutcome reports the outcome of one baseline refresh.
type BaselineRefreshOutcome struct {
	DriftOutcome
	Created bool `json:"created"`
	Updated bool `json:"updated"`
}

// RefreshBaseline rebuilds the candidate snapshot for one upstream from the
// store's deduped shape corpus, diffs it against the current stored baseline,
// and on a change (or first baseline) folds the differences into the deduped
// difference matrix and writes the new authoritative baseline. Every run
// records a drift-check outcome. The store is the single source of truth; no
// file is read or written.
func RefreshBaseline(
	ctx context.Context,
	store *capture.Store,
	opts BaselineRefreshOptions,
) (BaselineRefreshOutcome, error) {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	upstream := strings.TrimSpace(opts.Upstream)
	if upstream == "" {
		return BaselineRefreshOutcome{}, fmt.Errorf("baseline refresh: upstream is required")
	}

	if store == nil {
		return BaselineRefreshOutcome{}, fmt.Errorf("baseline refresh: capture store is required")
	}

	startedAt := clock.Now().UTC()
	outcome := BaselineRefreshOutcome{
		DriftOutcome: DriftOutcome{
			Upstream:  upstream,
			StartedAt: startedAt,
			Timestamp: startedAt,
			Diverged:  false,
			Summary:   "",
			Report:    nil,
		},
		Created: false,
		Updated: false,
	}

	shapes, err := store.ShapesForUpstream(ctx, upstream)
	if err != nil {
		return outcome, fmt.Errorf("baseline refresh: read shapes: %w", err)
	}

	versionTag := "live-" + startedAt.Format("20060102T150405")
	candidate, err := ExtractSnapshotFromShapes(
		shapes,
		SnapshotOptions{
			UpstreamName:               upstream,
			UpstreamVersion:            versionTag,
			IncludeUserAgentSubstrings: opts.IncludeUA,
			ExcludeUserAgentSubstrings: opts.ExcludeUA,
			RequireBodyKeys:            opts.RequireBodyKeys,
			ForbidBodyKeys:             opts.ForbidBodyKeys,
			MaxBodyDepth:               0,
			EnumThreshold:              0,
		},
	)
	if err != nil {
		// A no-op refresh (empty/filtered corpus) records no check row. The
		// periodic sweep owns steady-state cadence; the per-request refresher
		// records only meaningful changes, so its ~2s ticks do not pile up.
		log.WarnContext(
			ctx,
			"mitm.baseline.no_usable_shapes",
			"concern",
			"providers.mitm.wire",
			"component",
			"mitm",
			"upstream",
			upstream,
			"err",
			err,
		)

		return outcome, nil
	}

	existingRaw, hasExisting, err := store.CurrentBaseline(ctx, upstream)
	if err != nil {
		return outcome, fmt.Errorf("baseline refresh: read current baseline: %w", err)
	}

	if hasExisting {
		existing, err := unmarshalSnapshot(existingRaw)
		if err != nil {
			return outcome, fmt.Errorf("baseline refresh: decode current baseline: %w", err)
		}

		return updateBaselineIfDiverged(ctx, store, existing, candidate, outcome)
	}

	return initializeBaseline(ctx, store, candidate, outcome)
}

func initializeBaseline(
	ctx context.Context,
	store *capture.Store,
	candidate Snapshot,
	outcome BaselineRefreshOutcome,
) (BaselineRefreshOutcome, error) {
	outcome.Created = true
	outcome.Updated = true
	outcome.Summary = "initialized baseline for upstream=" + outcome.Upstream
	report := DiffReport{
		Upstream:       outcome.Upstream,
		MissingFlavors: nil,
		ExtraFlavors:   nil,
		FlavorReports:  nil,
	}
	err := putBaseline(ctx, store, outcome.Upstream, candidate, report, outcome.StartedAt)
	if err != nil {
		return skipUnstartedWriter(outcome, err)
	}

	store.RecordCheck(capture.DriftCheck{
		Timestamp: outcome.StartedAt,
		Upstream:  outcome.Upstream,
		Diverged:  false,
		Summary:   outcome.Summary,
	})

	return outcome, nil
}

func skipUnstartedWriter(
	outcome BaselineRefreshOutcome,
	err error,
) (BaselineRefreshOutcome, error) {
	if errors.Is(err, capture.ErrWriterNotReady) {
		outcome.Created = false
		outcome.Updated = false

		return outcome, nil
	}

	return outcome, err
}

func updateBaselineIfDiverged(
	ctx context.Context,
	store *capture.Store,
	existing Snapshot,
	candidate Snapshot,
	outcome BaselineRefreshOutcome,
) (BaselineRefreshOutcome, error) {
	report := DiffSnapshots(existing, candidate)
	outcome.setReport(report)
	if !outcome.Diverged {
		// The periodic sweep records checks when the baseline stays the same.
		return outcome, nil
	}

	store.RecordCheck(capture.DriftCheck{
		Timestamp: outcome.StartedAt,
		Upstream:  outcome.Upstream,
		Diverged:  true,
		Summary:   outcome.Summary,
	})
	outcome.Updated = true
	err := putBaseline(ctx, store, outcome.Upstream, candidate, report, outcome.StartedAt)

	return skipUnstartedWriter(outcome, err)
}

// putBaseline serializes the candidate snapshot, flattens the diff report into
// the deduped difference matrix, and persists both through one
// [capture.Store.PutBaseline] transaction.
func putBaseline(
	ctx context.Context,
	store *capture.Store,
	upstream string,
	candidate Snapshot,
	report DiffReport,
	ts time.Time,
) error {
	snapshotJSON, err := marshalSnapshot(candidate)
	if err != nil {
		slog.WarnContext(
			ctx,
			"mitm.baseline.encode_candidate_failed",
			"concern",
			"providers.mitm.wire",
			"upstream",
			upstream,
			"err",
			err,
		)

		return fmt.Errorf("baseline refresh: encode candidate: %w", err)
	}

	diffs := flattenDiffReport(upstream, report, ts)
	change := capture.BaselineChange{
		Timestamp: ts,
		Upstream:  upstream,
		Snapshot:  snapshotJSON,
		Diffs:     diffs,
	}
	if err := store.PutBaseline(ctx, change); err != nil {
		if errors.Is(err, capture.ErrWriterNotReady) {
			slog.DebugContext(
				ctx,
				"mitm.baseline.writer_not_ready",
				"concern",
				"providers.mitm.wire",
				"upstream",
				upstream,
			)

			return fmt.Errorf("baseline refresh: put baseline: %w", err)
		}

		slog.WarnContext(
			ctx,
			"mitm.baseline.put_baseline_failed",
			"concern",
			"providers.mitm.wire",
			"upstream",
			upstream,
			"err",
			err,
		)

		return fmt.Errorf("baseline refresh: put baseline: %w", err)
	}

	return nil
}

// flattenDiffReport turns a structured [DiffReport] into the flat list of
// [capture.BaselineDiff] rows the difference matrix dedupes on. Whole-flavor
// appearances and disappearances become one row each, and each per-flavor
// mismatch across the header, body, and signature categories becomes one row.
func flattenDiffReport(upstream string, report DiffReport, ts time.Time) []capture.BaselineDiff {
	var out []capture.BaselineDiff

	for _, slug := range report.MissingFlavors {
		out = append(
			out,
			fieldDiff(
				upstream,
				slug,
				baselineDiffFlavorMissing,
				slug,
				"flavor missing in candidate",
				ts,
			),
		)
	}

	for _, slug := range report.ExtraFlavors {
		out = append(
			out,
			fieldDiff(
				upstream,
				slug,
				baselineDiffFlavorExtra,
				slug,
				"flavor extra in candidate",
				ts,
			),
		)
	}

	for _, fr := range report.FlavorReports {
		out = append(out, flavorDiffs(upstream, fr, ts)...)
	}

	return out
}

func flavorDiffs(upstream string, fr FlavorDiffReport, ts time.Time) []capture.BaselineDiff {
	var out []capture.BaselineDiff
	if fr.UserAgentChange != nil {
		out = append(
			out,
			mismatchDiff(upstream, fr.Slug, baselineDiffUserAgent, *fr.UserAgentChange, ts),
		)
	}

	if fr.BetaFingerprintChange != nil {
		out = append(
			out,
			mismatchDiff(
				upstream,
				fr.Slug,
				baselineDiffBetaFingerprint,
				*fr.BetaFingerprintChange,
				ts,
			),
		)
	}

	for _, name := range fr.HeaderMissing {
		out = append(
			out,
			fieldDiff(
				upstream,
				fr.Slug,
				baselineDiffHeaderMissing,
				name,
				"header missing in candidate",
				ts,
			),
		)
	}

	for _, name := range fr.HeaderExtra {
		out = append(
			out,
			fieldDiff(
				upstream,
				fr.Slug,
				baselineDiffHeaderExtra,
				name,
				"header extra in candidate",
				ts,
			),
		)
	}

	for _, m := range fr.HeaderClassChanged {
		out = append(out, mismatchDiff(upstream, fr.Slug, baselineDiffHeaderClassChanged, m, ts))
	}

	for _, m := range fr.HeaderValuesDiff {
		out = append(out, mismatchDiff(upstream, fr.Slug, baselineDiffHeaderValuesDiff, m, ts))
	}

	for _, name := range fr.BodyMissing {
		out = append(
			out,
			fieldDiff(
				upstream,
				fr.Slug,
				baselineDiffBodyMissing,
				name,
				"body field missing in candidate",
				ts,
			),
		)
	}

	for _, name := range fr.BodyExtra {
		out = append(
			out,
			fieldDiff(
				upstream,
				fr.Slug,
				baselineDiffBodyExtra,
				name,
				"body field extra in candidate",
				ts,
			),
		)
	}

	return out
}

func mismatchDiff(
	upstream string,
	flavor string,
	category baselineDiffCategory,
	m DiffMismatch,
	ts time.Time,
) capture.BaselineDiff {
	return capture.BaselineDiff{
		Upstream:  upstream,
		Flavor:    flavor,
		Category:  string(category),
		Field:     m.Field,
		Before:    m.Expected,
		After:     m.Got,
		Reason:    m.Reason,
		FirstSeen: ts,
		LastSeen:  ts,
		SeenCount: 1,
	}
}

// fieldDiff builds one presence-style difference row (header/body added or
// removed) where the before and after values are not meaningful, so both are
// recorded empty.
func fieldDiff(
	upstream string,
	flavor string,
	category baselineDiffCategory,
	field string,
	reason string,
	ts time.Time,
) capture.BaselineDiff {
	return capture.BaselineDiff{
		Upstream:  upstream,
		Flavor:    flavor,
		Category:  string(category),
		Field:     field,
		Before:    "",
		After:     "",
		Reason:    reason,
		FirstSeen: ts,
		LastSeen:  ts,
		SeenCount: 1,
	}
}

// ProviderForUpstream maps an upstream slug to its routed provider family. It
// is the inverse of the drift writer's provider->upstream mapping.
func ProviderForUpstream(upstream string) string {
	name := strings.ToLower(strings.TrimSpace(upstream))
	switch {
	case strings.HasPrefix(name, "claude-"):
		return "claude"
	case strings.HasPrefix(name, "codex-"):
		return "codex"
	case name == "antigravity" || strings.HasPrefix(name, "antigravity-"):
		return "gemini"
	}

	return ""
}
