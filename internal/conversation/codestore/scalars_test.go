package codestore_test

import (
	"context"
	"reflect"
	"testing"

	"goodkind.io/clyde/internal/conversation/codestore"
	"goodkind.io/clyde/internal/conversation/staticembed"
	"goodkind.io/lm-semantic-search/collection"
)

// mixedScalar has a value in each field.
func mixedScalar(columnType collection.ScalarType, null bool) collection.ScalarValue {
	return collection.ScalarValue{
		Type:   columnType,
		Null:   null,
		String: "text",
		Bool:   true,
		Int64:  7,
	}
}

func scalarDeclaration() collection.Declaration {
	return collection.Declaration{
		ItemIDColumn: itemColumn,
		Scalars: []collection.ScalarColumn{
			{Name: itemColumn, Type: collection.ScalarTypeString, Nullable: true, MaxLength: 256},
			{Name: "label", Type: collection.ScalarTypeString, Nullable: true, MaxLength: 256},
			{Name: "flag", Type: collection.ScalarTypeBool, Nullable: true, MaxLength: 0},
			{Name: "number", Type: collection.ScalarTypeInt64, Nullable: true, MaxLength: 0},
		},
	}
}

func scalarHits(
	t *testing.T,
	store *codestore.Store,
	filter *collection.Filter,
) map[string]map[string]collection.ScalarCell {
	t.Helper()
	hits, err := store.Query(
		context.Background(),
		collection.QueryRequest{
			Collection:  testCollection,
			Declaration: scalarDeclaration(),
			Filter:      filter,
			Limit:       0,
		},
	)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}

	cells := make(map[string]map[string]collection.ScalarCell, len(hits))
	for _, hit := range hits {
		cells[hit.ID] = hit.Scalars
	}

	return cells
}

// TestValuesOutsideTheColumnTypeMatchTheReloadedRow writes values that have
// fields outside their column type through Upsert, UpdateRows, and
// BackfillScalars. Each request must return only the field of the column type
// before and after the store loads the row log again.
func TestValuesOutsideTheColumnTypeMatchTheReloadedRow(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	model, err := staticembed.Load()
	if err != nil {
		t.Fatalf("Load model: %v", err)
	}

	store, err := codestore.Open(root, staticembed.ModelName)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	ensure := collection.EnsureRequest{
		Collection:  testCollection,
		Declaration: scalarDeclaration(),
		Dimension:   staticembed.Dimensions,
	}
	if err := store.EnsureCollection(ctx, ensure); err != nil {
		t.Fatalf("EnsureCollection: %v", err)
	}

	mixed := func(null bool) map[string]collection.ScalarValue {
		return map[string]collection.ScalarValue{
			"label":  mixedScalar(collection.ScalarTypeInt64, null),
			"flag":   mixedScalar(collection.ScalarTypeString, null),
			"number": mixedScalar(collection.ScalarTypeBool, null),
		}
	}
	rows := make([]collection.Row, 0)

	for _, id := range []string{"upsert", "null", "update", "backfill"} {
		row := testRow(t, model, id, "claude:"+id, "content of "+id)

		switch id {
		case "upsert":
			row.Scalars = mixed(false)
		case "null":
			row.Scalars = mixed(true)
		}

		rows = append(rows, row)
	}

	if err := store.Upsert(ctx, testCollection, scalarDeclaration(), rows); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	updated, err := store.UpdateRows(
		ctx,
		testCollection,
		[]string{"update"},
		scalarDeclaration().Scalars,
		func(_ string, metadata string, _ map[string]collection.ScalarCell) (
			string,
			map[string]collection.ScalarValue,
			bool,
			error,
		) {
			return metadata, mixed(false), true, nil
		},
	)
	if err != nil || updated != 1 {
		t.Fatalf("UpdateRows = %d, %v; want 1 row", updated, err)
	}

	changed, _, err := store.BackfillScalars(
		ctx,
		testCollection,
		collection.ScalarBackfill{
			ItemColumn: itemColumn,
			Columns:    scalarDeclaration().Scalars[1:],
			Values: map[string]map[string]collection.ScalarValue{
				"claude:backfill": mixed(false),
			},
			LegacyPathFamilies: nil,
			DryRun:             false,
		},
	)
	if err != nil || changed != 1 {
		t.Fatalf("BackfillScalars = %d, %v; want 1 row", changed, err)
	}

	filters := map[string]collection.Filter{
		"label":  collection.ColumnEquals("label", collection.StringScalar("text")),
		"flag":   collection.ColumnEquals("flag", collection.BoolScalar(true)),
		"number": collection.ColumnEquals("number", collection.Int64Scalar(7)),
	}
	check := func(phase string, checked *codestore.Store) {
		all := scalarHits(t, checked, nil)

		for _, id := range []string{"upsert", "update", "backfill"} {
			want := map[string]collection.ScalarCell{
				itemColumn: all[id][itemColumn],
				"label":    collection.ValueCell("label", collection.StringScalar("text")),
				"flag":     collection.ValueCell("flag", collection.BoolScalar(true)),
				"number":   collection.ValueCell("number", collection.Int64Scalar(7)),
			}
			if !reflect.DeepEqual(all[id], want) {
				t.Errorf("%s: row %s has %+v, want %+v", phase, id, all[id], want)
			}
		}

		for _, column := range scalarDeclaration().Scalars[1:] {
			if got := all["null"][column.Name]; got != collection.NullCell(column.Name) {
				t.Errorf("%s: the null cell of %s is %+v", phase, column.Name, got)
			}
		}

		for name, filter := range filters {
			if got := scalarHits(t, checked, &filter); len(got) != 3 {
				t.Errorf("%s: the %s filter selects %d rows, want 3", phase, name, len(got))
			}
		}
	}

	check("before the reload", store)

	reopened, err := codestore.Open(root, staticembed.ModelName)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer reopened.Close()
	check("after the reload", reopened)
}
