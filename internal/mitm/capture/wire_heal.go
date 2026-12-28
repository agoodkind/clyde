package capture

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"goodkind.io/clyde/internal/clock"
)

const wireHealColUpstream = "upstream"

var (
	errNilWireHealStore      = errors.New("capture: PutWireHealRule on nil store")
	errWireHealMissingFields = errors.New("capture: PutWireHealRule missing required fields")
)

// WireHealKind identifies the type of persisted wire self-healing rule.
type WireHealKind string

const (
	// WireHealStripBeta strips a rejected beta token from the outbound beta header.
	WireHealStripBeta WireHealKind = "strip_beta"
	// WireHealOmitBodyField omits a rejected optional synthetic body field.
	WireHealOmitBodyField WireHealKind = "omit_body_field"
)

// WireHealRule stores one learned wire override in state.db so self-healing
// decisions survive daemon restarts and evolve when a newer baseline arrives.
type WireHealRule struct {
	Provider          string
	Upstream          string
	Model             string
	FlavorSlug        string
	Kind              WireHealKind
	Target            string
	Reason            string
	BaselineUpdatedAt int64
	FirstSeen         int64
	LastSeen          int64
	HitCount          int64
}

// PutWireHealRule inserts or updates a learned wire self-healing rule in
// state.db.
//
// Rules persist across daemon restarts without a time-based expiry; callers
// pass the current baseline timestamp so ActiveWireHealRules can retire rules
// when a newer baseline snapshot arrives.
//
// Example input:
//
//	WireHealRule{
//		Provider:          "anthropic",
//		Upstream:          "claude-code",
//		Model:             "claude-haiku-5-5",
//		FlavorSlug:        "claude-code-interactive-default",
//		Kind:              WireHealStripBeta,
//		Target:            "evaluate-safeguards-2026-11-21-grffcm",
//		BaselineUpdatedAt: 1798334230395325000,
//	}
func (s *Store) PutWireHealRule(ctx context.Context, rule WireHealRule) error {
	if s == nil {
		return errNilWireHealStore
	}

	if !s.WriterReady() {
		return ErrWriterNotReady
	}

	provider := strings.ToLower(strings.TrimSpace(rule.Provider))
	upstreamName := strings.ToLower(strings.TrimSpace(rule.Upstream))
	model := strings.TrimSpace(rule.Model)
	flavorSlug := strings.TrimSpace(rule.FlavorSlug)
	target := strings.ToLower(strings.TrimSpace(rule.Target))
	if provider == "" || upstreamName == "" || model == "" || rule.Kind == "" || target == "" {
		return errWireHealMissingFields
	}

	now := clock.Now().UnixNano()
	firstSeen := rule.FirstSeen
	if firstSeen == 0 {
		firstSeen = now
	}

	lastSeen := rule.LastSeen
	if lastSeen == 0 {
		lastSeen = now
	}

	query, args, err := sq.Insert("wire_heal_rules").
		Columns(
			"provider",
			wireHealColUpstream,
			"model",
			"flavor_slug",
			"kind",
			"target",
			"reason",
			"baseline_updated_at",
			"first_seen",
			"last_seen",
			"hit_count",
		).
		Values(
			provider,
			upstreamName,
			model,
			flavorSlug,
			string(rule.Kind),
			target,
			strings.TrimSpace(rule.Reason),
			rule.BaselineUpdatedAt,
			firstSeen,
			lastSeen,
			1,
		).
		Suffix(
			`ON CONFLICT(provider, upstream, model, flavor_slug, kind, target) DO UPDATE SET
			reason=excluded.reason,
			baseline_updated_at=MAX(wire_heal_rules.baseline_updated_at, excluded.baseline_updated_at),
			last_seen=excluded.last_seen,
			hit_count=wire_heal_rules.hit_count+1`,
		).
		ToSql()
	if err != nil {
		return fmt.Errorf("capture: build wire_heal_rules upsert: %w", err)
	}

	if _, err := s.stateDB.ExecContext(ctx, query, args...); err != nil {
		s.log.WarnContext(
			ctx,
			"mitm.capture.put_wire_heal_rule_failed",
			"provider",
			provider,
			"model",
			model,
			"kind",
			string(rule.Kind),
			"target",
			target,
			"err",
			err,
		)

		return fmt.Errorf("capture: upsert wire_heal_rules: %w", err)
	}

	s.noteWrite()

	return nil
}

// ActiveWireHealRules returns all persisted wire self-healing rules for
// (provider, upstream, model) matching flavorSlug or wildcard "*" whose
// baseline_updated_at is at least currentBaselineUpdatedAt.
//
// When a newer baseline snapshot is captured, currentBaselineUpdatedAt
// advances past older rules so Clyde automatically re-evaluates against the
// new baseline.
//
// Example output:
//
//	[]WireHealRule{{Kind: WireHealOmitBodyField, Target: "thread"}}
func (s *Store) ActiveWireHealRules(
	ctx context.Context,
	provider string,
	upstream string,
	model string,
	flavorSlug string,
	currentBaselineUpdatedAt time.Time,
) ([]WireHealRule, error) {
	if s == nil {
		return nil, nil
	}

	stateDB := s.stateDB
	if stateDB == nil {
		return nil, nil
	}

	prov := strings.ToLower(strings.TrimSpace(provider))
	upstreamName := strings.ToLower(strings.TrimSpace(upstream))
	mod := strings.TrimSpace(model)
	slug := strings.TrimSpace(flavorSlug)
	if prov == "" || upstreamName == "" || mod == "" {
		return nil, nil
	}

	query, args, err := buildActiveWireHealQuery(
		prov,
		upstreamName,
		mod,
		slug,
		currentBaselineUpdatedAt,
	).ToSql()
	if err != nil {
		s.log.WarnContext(ctx, "mitm.capture.wire_heal_select_build_failed", "err", err)

		return nil, fmt.Errorf("capture: build wire_heal_rules select: %w", err)
	}

	rows, err := stateDB.QueryContext(ctx, query, args...)
	if err != nil {
		s.log.WarnContext(ctx, "mitm.capture.wire_heal_query_failed", "err", err)

		return nil, fmt.Errorf("capture: query wire_heal_rules: %w", err)
	}

	defer func() { _ = rows.Close() }()

	var out []WireHealRule

	for rows.Next() {
		var rule WireHealRule
		var kindRaw string
		if err := rows.Scan(
			&rule.Provider,
			&rule.Upstream,
			&rule.Model,
			&rule.FlavorSlug,
			&kindRaw,
			&rule.Target,
			&rule.Reason,
			&rule.BaselineUpdatedAt,
			&rule.FirstSeen,
			&rule.LastSeen,
			&rule.HitCount,
		); err != nil {
			s.log.WarnContext(ctx, "mitm.capture.wire_heal_scan_failed", "err", err)

			return nil, fmt.Errorf("capture: scan wire_heal_rules: %w", err)
		}

		rule.Kind = WireHealKind(kindRaw)
		out = append(out, rule)
	}

	if err := rows.Err(); err != nil {
		s.log.WarnContext(ctx, "mitm.capture.wire_heal_rows_failed", "err", err)

		return nil, fmt.Errorf("capture: iterate wire_heal_rules: %w", err)
	}

	return out, nil
}

func buildActiveWireHealQuery(
	provider string,
	upstreamName string,
	model string,
	flavorSlug string,
	currentBaselineUpdatedAt time.Time,
) sq.SelectBuilder {
	builder := sq.Select(
		"provider",
		wireHealColUpstream,
		"model",
		"flavor_slug",
		"kind",
		"target",
		"reason",
		"baseline_updated_at",
		"first_seen",
		"last_seen",
		"hit_count",
	).
		From(
			"wire_heal_rules",
		).
		Where(sq.Eq{
			"provider":          provider,
			wireHealColUpstream: upstreamName,
			"model":             model,
		}).
		Where(sq.Eq{
			"flavor_slug": []string{flavorSlug, "*", ""},
		}).
		OrderBy(
			"id ASC",
		)

	if !currentBaselineUpdatedAt.IsZero() {
		builder = builder.Where(sq.GtOrEq{
			"baseline_updated_at": currentBaselineUpdatedAt.UnixNano(),
		})
	}

	return builder
}
