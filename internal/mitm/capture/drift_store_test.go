package capture_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"goodkind.io/clyde/internal/mitm/capture"
)

func openUnstartedStore(t *testing.T) *capture.Store {
	t.Helper()

	path := filepath.Join(t.TempDir(), "capture.db")
	store, err := capture.Open(
		context.Background(),
		capture.Config{DBPath: path, Dir: filepath.Dir(path), LegacyDBPath: path},
		nil,
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	t.Cleanup(func() { _ = store.Close(context.Background(), "test cleanup") })

	return store
}

func TestPutBaselineBeforeStartWriterReturnsErrWriterNotReady(t *testing.T) {
	store := openUnstartedStore(t)

	err := store.PutBaseline(
		context.Background(),
		capture.BaselineChange{
			Upstream:  "claude",
			Snapshot:  json.RawMessage(`{}`),
			Timestamp: time.Now(),
		},
	)
	if !errors.Is(err, capture.ErrWriterNotReady) {
		t.Fatalf("PutBaseline error = %v, want ErrWriterNotReady", err)
	}

	err = store.InsertShape(context.Background(), capture.DriftShape{Upstream: "claude"})
	if !errors.Is(err, capture.ErrWriterNotReady) {
		t.Fatalf("InsertShape error = %v, want ErrWriterNotReady", err)
	}
}

func TestDriftReadsBeforeStartWriterReturnEmpty(t *testing.T) {
	assertDriftReadsEmpty(t, openUnstartedStore(t), "claude")
}

func assertDriftReadsEmpty(t *testing.T, store *capture.Store, upstream string) {
	t.Helper()
	ctx := context.Background()

	snapshot, found, err := store.CurrentBaseline(ctx, upstream)
	if err != nil || found || snapshot != nil {
		t.Fatalf("CurrentBaseline = %s, %v, %v", snapshot, found, err)
	}

	updatedAt, err := store.CurrentBaselineUpdatedAt(ctx, upstream)
	if err != nil || updatedAt != 0 {
		t.Fatalf("CurrentBaselineUpdatedAt = %d, %v", updatedAt, err)
	}

	hasShapes, err := store.HasShapes(ctx, upstream)
	if err != nil || hasShapes {
		t.Fatalf("HasShapes = %v, %v", hasShapes, err)
	}

	shapes, err := store.ShapesForUpstream(ctx, upstream)
	if err != nil || len(shapes) != 0 {
		t.Fatalf("ShapesForUpstream = %d, %v", len(shapes), err)
	}

	diffs, err := store.BaselineDiffs(ctx, upstream)
	if err != nil || len(diffs) != 0 {
		t.Fatalf("BaselineDiffs = %d, %v", len(diffs), err)
	}
}

// waitForShapeCount polls a fresh verifier connection until drift_shapes holds
// at least want rows for the upstream, so a test can assert against the
// async-committed corpus without closing the live store.
func waitForShapeCount(t *testing.T, store *retentionTestStore, upstream string, want int) {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+store.statePath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("open shape verifier: %v", err)
	}

	defer func() { _ = db.Close() }()
	deadline := time.Now().Add(2 * time.Second)

	for {
		var n int
		if scanErr := db.QueryRow(testCountUpstreamShapesSQL, upstream).Scan(&n); scanErr == nil &&
			n >= want {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d drift_shapes rows for upstream %q", want, upstream)
		}

		time.Sleep(5 * time.Millisecond)
	}
}

// waitForShapeSeenCount polls a fresh verifier connection until the drift_shapes
// seen_count for the upstream and fingerprint reaches at least want. RecordShape
// commits asynchronously, so waiting only for the row to exist (waitForShapeCount)
// races the later dedup upserts; a test asserting the final seen_count must wait
// for that count, not just the row.
func waitForShapeSeenCount(
	t *testing.T,
	store *retentionTestStore,
	upstream string,
	fingerprint string,
	want int,
) {
	t.Helper()
	// Keep the busy timeout well under the poll deadline: a locked query returns
	// quickly and the loop retries, rather than blocking past the deadline.
	db, err := sql.Open("sqlite3", "file:"+store.statePath+"?_busy_timeout=200")
	if err != nil {
		t.Fatalf("open shape verifier: %v", err)
	}

	defer func() { _ = db.Close() }()
	deadline := time.Now().Add(2 * time.Second)

	for {
		var seen sql.NullInt64
		scanErr := db.QueryRow(testShapeSeenCountSQL, upstream, fingerprint).Scan(&seen)
		if scanErr == nil && seen.Valid && int(seen.Int64) >= want {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf(
				"timed out waiting for seen_count>=%d for upstream %q fingerprint %q",
				want,
				upstream,
				fingerprint,
			)
		}

		time.Sleep(5 * time.Millisecond)
	}
}

func sampleShape(upstream, fingerprint string, ts time.Time) capture.DriftShape {
	return capture.DriftShape{
		Timestamp:      ts,
		Provider:       "claude",
		Upstream:       upstream,
		Fingerprint:    fingerprint,
		Method:         "POST",
		Path:           "/v1/messages",
		URL:            "https://api.anthropic.com/v1/messages",
		RequestHeaders: map[string]string{"user-agent": "claude-cli/2.1.0"},
		RequestBody: json.RawMessage(
			`{"body_type":"json_object","keys":["messages","model"]}`,
		),
		BillingAttestation: "cch-token",
		RequestFeatures:    json.RawMessage(`{"model_id":"claude-sonnet"}`),
	}
}

func TestRecordShapeDedupBumpsSeenCount(t *testing.T) {
	store := openRetentionStore(t, capture.Config{})
	ts := time.Unix(1700000000, 0)
	store.RecordShape(sampleShape("claude-code", "fp-1", ts))
	store.RecordShape(sampleShape("claude-code", "fp-1", ts.Add(time.Minute)))
	store.RecordShape(sampleShape("claude-code", "fp-1", ts.Add(2*time.Minute)))
	// Wait for the final dedup count, not just the row: the three RecordShape
	// upserts commit asynchronously, so asserting after only the row exists races
	// the second and third upserts.
	waitForShapeSeenCount(t, store, "claude-code", "fp-1", 3)

	db := openRetentionVerifier(t, store.statePath)
	var rows, seen int
	if err := db.QueryRow(testShapeDedupCountsSQL).Scan(&rows, &seen); err != nil {
		t.Fatalf("scan shape: %v", err)
	}

	if rows != 1 {
		t.Fatalf("drift_shapes rows=%d want 1 (dedup)", rows)
	}

	// Three identical fingerprints: first insert sets seen_count=1, two upserts
	// bump it to 3.
	if seen != 3 {
		t.Fatalf("seen_count=%d want 3", seen)
	}
}

func TestRecordShapeDistinctFingerprintAddsRow(t *testing.T) {
	store := openRetentionStore(t, capture.Config{})
	ts := time.Unix(1700000000, 0)
	store.RecordShape(sampleShape("claude-code", "fp-1", ts))
	store.RecordShape(sampleShape("claude-code", "fp-2", ts))
	waitForShapeCount(t, store, "claude-code", 2)

	db := openRetentionVerifier(t, store.statePath)
	var rows int
	if err := db.QueryRow(testCountClaudeShapesSQL).Scan(&rows); err != nil {
		t.Fatalf("scan: %v", err)
	}

	if rows != 2 {
		t.Fatalf("drift_shapes rows=%d want 2 (distinct fingerprints)", rows)
	}
}

func TestShapesForUpstreamPreservesFirstSample(t *testing.T) {
	const upstream = "claude-code"
	const fingerprint = "fp-1"
	store := openRetentionStore(t, capture.Config{})
	ts := time.Unix(1700000000, 0)
	lastSeen := ts.Add(time.Minute)
	first := sampleShape(upstream, fingerprint, ts)
	first.RequestHeaders["content-length"] = "100"
	repeat := sampleShape(upstream, fingerprint, lastSeen)
	repeat.RequestHeaders["content-length"] = "200"
	repeat.BillingAttestation = "later-attestation"
	delayed := sampleShape(upstream, fingerprint, ts.Add(time.Second))
	delayed.RequestHeaders["content-length"] = "300"
	delayed.BillingAttestation = "delayed-attestation"
	store.RecordShape(first)
	store.RecordShape(repeat)
	store.RecordShape(delayed)
	// Wait for all three observations before reading the shared row.
	waitForShapeSeenCount(t, store, upstream, fingerprint, 3)

	shapes, err := store.ShapesForUpstream(t.Context(), upstream)
	if err != nil {
		t.Fatalf("ShapesForUpstream: %v", err)
	}

	if len(shapes) != 1 {
		t.Fatalf("shapes=%d want 1", len(shapes))
	}

	if shapes[0].SeenCount != 3 {
		t.Fatalf("SeenCount=%d want 3", shapes[0].SeenCount)
	}

	if !shapes[0].Timestamp.Equal(lastSeen) {
		t.Fatalf("last seen=%v want %v", shapes[0].Timestamp, lastSeen)
	}

	if shapes[0].RequestHeaders["content-length"] != first.RequestHeaders["content-length"] {
		t.Fatalf(
			"stored headers=%v want first sample headers %v",
			shapes[0].RequestHeaders,
			first.RequestHeaders,
		)
	}

	if shapes[0].BillingAttestation != first.BillingAttestation {
		t.Fatalf(
			"BillingAttestation=%q want %q",
			shapes[0].BillingAttestation,
			first.BillingAttestation,
		)
	}
}

func TestPutBaselineUpsertsAndDedupsDiffs(t *testing.T) {
	store := openRetentionStore(t, capture.Config{})
	ctx := context.Background()
	ts := time.Unix(1700000000, 0)

	change := capture.BaselineChange{
		Timestamp: ts,
		Upstream:  "claude-code",
		Snapshot:  json.RawMessage(`{"upstream":{"name":"claude-code"},"flavors":[]}`),
		Diffs: []capture.BaselineDiff{
			{
				Upstream:  "claude-code",
				Flavor:    "claude-cli",
				Category:  "header_extra",
				Field:     "x-new",
				Before:    "",
				After:     "",
				Reason:    "extra",
				FirstSeen: ts,
				LastSeen:  ts,
				SeenCount: 1,
			},
		},
	}
	if err := store.PutBaseline(ctx, change); err != nil {
		t.Fatalf("PutBaseline: %v", err)
	}

	// Second baseline with the same diff bumps seen_count, not a new row; the
	// baselines row is upserted in place.
	change.Timestamp = ts.Add(time.Hour)
	change.Snapshot = json.RawMessage(
		`{"upstream":{"name":"claude-code","version":"v2"},"flavors":[]}`,
	)
	change.Diffs[0].LastSeen = change.Timestamp
	if err := store.PutBaseline(ctx, change); err != nil {
		t.Fatalf("PutBaseline second: %v", err)
	}

	db := openRetentionVerifier(t, store.statePath)
	var baselineRows int
	if err := db.QueryRow(testCountClaudeBaselinesSQL).Scan(&baselineRows); err != nil {
		t.Fatalf("count baselines: %v", err)
	}

	if baselineRows != 1 {
		t.Fatalf("baselines rows=%d want 1 (upsert in place)", baselineRows)
	}

	var diffRows, diffSeen int
	if err := db.QueryRow(testBaselineDiffCountsSQL).Scan(&diffRows, &diffSeen); err != nil {
		t.Fatalf("count diffs: %v", err)
	}

	if diffRows != 1 {
		t.Fatalf("baseline_diffs rows=%d want 1 (dedup)", diffRows)
	}

	if diffSeen != 2 {
		t.Fatalf("baseline_diffs seen_count=%d want 2", diffSeen)
	}
}

func TestCurrentBaselineAndUpdatedAt(t *testing.T) {
	store := openRetentionStore(t, capture.Config{})
	ctx := context.Background()
	ts := time.Unix(1700000000, 0)

	if _, ok, err := store.CurrentBaseline(ctx, "claude-code"); err != nil || ok {
		t.Fatalf("CurrentBaseline empty: ok=%v err=%v want ok=false", ok, err)
	}

	if updatedAt, err := store.CurrentBaselineUpdatedAt(ctx, "claude-code"); err != nil ||
		updatedAt != 0 {
		t.Fatalf("CurrentBaselineUpdatedAt empty=%d err=%v want 0", updatedAt, err)
	}

	snap := json.RawMessage(`{"upstream":{"name":"claude-code"},"flavors":[]}`)
	if err := store.PutBaseline(
		ctx,
		capture.BaselineChange{Timestamp: ts, Upstream: "claude-code", Snapshot: snap, Diffs: nil},
	); err != nil {
		t.Fatalf("PutBaseline: %v", err)
	}

	raw, ok, err := store.CurrentBaseline(ctx, "claude-code")
	if err != nil || !ok {
		t.Fatalf("CurrentBaseline: ok=%v err=%v want ok=true", ok, err)
	}

	if string(raw) != string(snap) {
		t.Fatalf("CurrentBaseline=%q want %q", string(raw), string(snap))
	}

	updatedAt, err := store.CurrentBaselineUpdatedAt(ctx, "claude-code")
	if err != nil {
		t.Fatalf("CurrentBaselineUpdatedAt: %v", err)
	}

	if updatedAt != ts.UnixNano() {
		t.Fatalf("updated_at=%d want %d", updatedAt, ts.UnixNano())
	}
}

func TestRecordCheckInsertsRow(t *testing.T) {
	store := openRetentionStore(t, capture.Config{})
	store.RecordCheck(capture.DriftCheck{
		Timestamp: time.Unix(1700000000, 0),
		Upstream:  "claude-code",
		Diverged:  true,
		Summary:   "drift",
	})

	db := openRetentionVerifier(t, store.statePath)
	deadline := time.Now().Add(2 * time.Second)

	for {
		var n, diverged int
		err := db.QueryRow(testDriftCheckCountsSQL).Scan(&n, &diverged)
		if err == nil && n >= 1 {
			if diverged != 1 {
				t.Fatalf("drift_checks diverged=%d want 1", diverged)
			}

			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for drift_checks row")
		}

		time.Sleep(5 * time.Millisecond)
	}
}
