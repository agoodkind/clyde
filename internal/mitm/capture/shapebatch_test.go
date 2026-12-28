package capture

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// singleShapeUpsertSQL is the statement that earlier versions ran for each
// shape in its own transaction.
//
//go:embed testdata/single_shape_upsert.sql
var singleShapeUpsertSQL string

//go:embed testdata/shape_rows.sql
var shapeRowsSQL string

// mixedShapes returns shapes with late timestamps and empty bodies, because a
// merge must treat both as the single inserts do.
func mixedShapes(count int, start time.Time) []DriftShape {
	shapes := make([]DriftShape, 0, count)
	for index := range count {
		shape := DriftShape{
			Timestamp:          start.Add(time.Duration((index*37)%count) * time.Second),
			Provider:           fmt.Sprintf("provider-%d", index),
			Upstream:           []string{"claude-code", "codex"}[index%3/2],
			Fingerprint:        fmt.Sprintf("fingerprint-%d", index%3),
			Method:             "POST",
			Path:               fmt.Sprintf("/v1/%d", index),
			URL:                fmt.Sprintf("https://localhost/v1/%d", index),
			RequestHeaders:     map[string]string{"content-length": fmt.Sprint(index)},
			BillingAttestation: fmt.Sprintf("attestation-%d", index),
		}
		if index%4 == 1 {
			shape.RequestBody = json.RawMessage(fmt.Sprintf(`{"body":%d}`, index))
		}

		if index%5 == 2 {
			shape.RequestFeatures = json.RawMessage(fmt.Sprintf(`{"feature":%d}`, index))
		}

		shapes = append(shapes, shape)
	}

	return shapes
}

func insertShapesSingly(t *testing.T, database *sql.DB, shapes []DriftShape) {
	t.Helper()

	for _, shape := range shapes {
		if _, err := database.Exec(
			singleShapeUpsertSQL,
			shape.Provider,
			shape.Upstream,
			shape.Fingerprint,
			shape.Timestamp.UnixNano(),
			shape.Timestamp.UnixNano(),
			shape.Method,
			shape.Path,
			shape.URL,
			encodeStringMap(shape.RequestHeaders),
			jsonOrEmpty(shape.RequestBody),
			shape.BillingAttestation,
			jsonOrEmpty(shape.RequestFeatures),
		); err != nil {
			t.Fatal(err)
		}
	}
}

func shapeRows(t *testing.T, database *sql.DB) []string {
	t.Helper()

	rows, err := database.Query(shapeRowsSQL)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = rows.Close() }()

	var found []string

	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}

		found = append(found, row)
	}

	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	return found
}

// TestMergedShapesEqualSingleInserts sends two groups. The second group
// updates the rows of the first group.
func TestMergedShapesEqualSingleInserts(t *testing.T) {
	synctest.Test(
		t,
		func(t *testing.T) {
			reference, err := sql.Open(
				"sqlite3",
				"file:"+filepath.Join(t.TempDir(), "reference.db"),
			)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = reference.Close() }()
			if _, err := reference.Exec(stateSchemaSQL); err != nil {
				t.Fatal(err)
			}

			store := openTestStore(t, Config{})
			shapes := mixedShapes(200, testCaptureHour)

			for group := range slices.Chunk(shapes, 100) {
				before := store.writes.Load()

				for _, shape := range group {
					store.RecordShape(shape)
					time.Sleep(time.Millisecond)
				}

				time.Sleep(defaultSaveDelay / 2)
				synctest.Wait()

				if commits := store.writes.Load() - before; commits != 0 {
					t.Fatalf("store committed %d times before the save delay ended", commits)
				}

				time.Sleep(defaultSaveDelay)
				synctest.Wait()

				if commits := store.writes.Load() - before; commits != 1 {
					t.Fatalf("store committed %d times for one save delay, want 1", commits)
				}

				insertShapesSingly(t, reference, group)

				got, want := shapeRows(t, store.stateDB), shapeRows(t, reference)
				if len(want) != 3 || !slices.Equal(got, want) {
					t.Fatalf("merged rows differ:\ngot  %v\nwant %v", got, want)
				}
			}

			if err := store.Close(context.Background(), "test"); err != nil {
				t.Fatal(err)
			}
		},
	)
}

func TestInvalidShapeDoesNotStopItsBatch(t *testing.T) {
	store := openTestStore(t, Config{})
	if _, err := store.stateDB.Exec(
		`CREATE TRIGGER reject BEFORE INSERT ON drift_shapes WHEN new.fingerprint = 'invalid' BEGIN SELECT RAISE(ABORT, 'rejected'); END`,
	); err != nil {
		t.Fatal(err)
	}

	batch := newShapeBatch()

	for _, fingerprint := range []string{"first", "invalid", "later"} {
		batch.add(DriftShape{
			Timestamp:   testCaptureHour,
			Upstream:    "test",
			Fingerprint: fingerprint,
		})
	}

	store.insertShapes(t.Context(), batch.shapes)

	if rows := shapeRows(t, store.stateDB); len(rows) != 2 {
		t.Errorf("saved %d shapes, want 2", len(rows))
	}
}
