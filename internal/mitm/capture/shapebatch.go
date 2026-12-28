package capture

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	sq "github.com/Masterminds/squirrel"
)

// shapeKey is the unique key of one drift_shapes row.
type shapeKey struct {
	upstream    string
	fingerprint string
}

// mergedShape is the result of one or more observations of one shape. The
// first observation supplies the sample, as a separate insert for each
// observation does.
type mergedShape struct {
	sample    DriftShape
	firstSeen time.Time
	lastSeen  time.Time
	count     int
}

func newMergedShape(shape DriftShape) mergedShape {
	return mergedShape{
		sample:    shape,
		firstSeen: shape.Timestamp,
		lastSeen:  shape.Timestamp,
		count:     1,
	}
}

func (merged *mergedShape) add(shape DriftShape) {
	merged.count++
	if shape.Timestamp.After(merged.lastSeen) {
		merged.lastSeen = shape.Timestamp
	}

	if len(shape.RequestBody) > 0 {
		merged.sample.RequestBody = shape.RequestBody
	}

	if len(shape.RequestFeatures) > 0 {
		merged.sample.RequestFeatures = shape.RequestFeatures
	}
}

// shapeBatch merges the shapes of one save delay in arrival order.
type shapeBatch struct {
	shapes    []mergedShape
	positions map[shapeKey]int
	received  int
}

func newShapeBatch() shapeBatch {
	return shapeBatch{shapes: nil, positions: map[shapeKey]int{}, received: 0}
}

func (batch *shapeBatch) add(shape DriftShape) {
	batch.received++

	key := shapeKey{upstream: shape.Upstream, fingerprint: shape.Fingerprint}
	if position, found := batch.positions[key]; found {
		batch.shapes[position].add(shape)

		return
	}

	batch.positions[key] = len(batch.shapes)
	batch.shapes = append(batch.shapes, newMergedShape(shape))
}

// insertShapes writes the merged shapes in one transaction. After a failure
// it writes each shape alone, because one invalid shape must not stop the
// others.
func (s *Store) insertShapes(ctx context.Context, shapes []mergedShape) {
	if len(shapes) == 0 {
		return
	}

	if err := s.writeShapes(ctx, shapes); err == nil || len(shapes) == 1 {
		return
	}

	for index := range shapes {
		_ = s.writeShapes(ctx, shapes[index:index+1])
	}
}

func (s *Store) writeShapes(ctx context.Context, shapes []mergedShape) error {
	upstream := shapes[0].sample.Upstream

	transaction, err := s.stateDB.BeginTx(ctx, nil)
	if err != nil {
		return s.shapeFailure(ctx, upstream, err)
	}

	defer func() { _ = transaction.Rollback() }()

	for _, shape := range shapes {
		if err := s.upsertShape(ctx, transaction, shape); err != nil {
			return err
		}
	}

	if err := transaction.Commit(); err != nil {
		return s.shapeFailure(ctx, upstream, err)
	}

	s.noteWrite()

	return nil
}

func (s *Store) shapeFailure(ctx context.Context, upstream string, err error) error {
	s.log.WarnContext(ctx, "mitm.capture.insert_shape_failed", "upstream", upstream, "err", err)

	return fmt.Errorf("capture: insert shape for upstream %q: %w", upstream, err)
}

func (s *Store) upsertShape(
	ctx context.Context,
	transaction *sql.Tx,
	shape mergedShape,
) error {
	sample := shape.sample
	query, args, err := sq.Insert("drift_shapes").
		Columns(
			"provider",
			"upstream",
			"fingerprint",
			"first_seen",
			"last_seen",
			"seen_count",
			"method",
			"path",
			"url",
			"request_headers",
			"request_body",
			"billing_attestation",
			"request_features",
		).
		Values(
			sample.Provider,
			sample.Upstream,
			sample.Fingerprint,
			shape.firstSeen.UnixNano(),
			shape.lastSeen.UnixNano(),
			shape.count,
			sample.Method,
			sample.Path,
			sample.URL,
			encodeStringMap(sample.RequestHeaders),
			jsonOrEmpty(sample.RequestBody),
			sample.BillingAttestation,
			jsonOrEmpty(sample.RequestFeatures),
		).
		Suffix(
			`ON CONFLICT(upstream, fingerprint) DO UPDATE SET
			last_seen=MAX(drift_shapes.last_seen, excluded.last_seen),
			seen_count=drift_shapes.seen_count+excluded.seen_count,
			request_body=CASE
				WHEN excluded.request_body != '' THEN excluded.request_body
				ELSE drift_shapes.request_body
			END,
			request_features=CASE
				WHEN excluded.request_features != '' THEN excluded.request_features
				ELSE drift_shapes.request_features
			END`,
		).
		ToSql()
	if err != nil {
		return s.shapeFailure(ctx, sample.Upstream, err)
	}

	if _, err := transaction.ExecContext(ctx, query, args...); err != nil {
		return s.shapeFailure(ctx, sample.Upstream, err)
	}

	return nil
}
