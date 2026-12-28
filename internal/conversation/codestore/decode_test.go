package codestore

import (
	"fmt"
	"testing"

	"goodkind.io/lm-semantic-search/collection"
)

// TestLoadedRowsCopyTextsFromThePayload decodes records into one payload
// buffer. Each new record overwrites the ID, path, and column text of the
// earlier record in that buffer. The test then reads the rows of all records.
func TestLoadedRowsCopyTextsFromThePayload(t *testing.T) {
	stored := selectorCollection(t, collection.ScalarTypeString, nil, nil)
	columns := stored.header.Declaration.Scalars

	for step := range 1000 {
		number := step % 500
		record := emptyRecord(recordUpsert, fmt.Appendf(nil, "row-%016x", number))
		record.relativePath = fmt.Appendf(nil, "folder/with/a/long/name/%d", number)
		record.cells = []storedCell{
			{column: 0, value: collection.StringScalar(fmt.Sprintf("item-%d", number))},
		}

		encoded, err := encodeRecord(record, columns)
		if err != nil {
			t.Fatal(err)
		}

		payload := stored.scratch.payloadOf(len(encoded))
		copy(payload, encoded)

		decoded, err := stored.scratch.decode(payload, columns)
		if err != nil {
			t.Fatal(err)
		}

		if err := stored.apply(decoded); err != nil {
			t.Fatal(err)
		}
	}

	if stored.table.count() != 500 || stored.dead != 500 {
		t.Fatalf("the table has %d rows and %d dead records", stored.table.count(), stored.dead)
	}

	for position := range 500 {
		id, path := stored.table.id(position), stored.table.path(position)
		item := stored.cell(position, columns[0]).Value.String

		if id != fmt.Sprintf("row-%016x", position) ||
			path != fmt.Sprintf("folder/with/a/long/name/%d", position) ||
			item != fmt.Sprintf("item-%d", position) {
			t.Fatalf("row %d has ID %q, path %q, and item %q", position, id, path, item)
		}
	}

	allocations := testing.AllocsPerRun(
		100,
		func() {
			decoded, err := stored.scratch.decode(stored.scratch.payload, columns)
			if err != nil {
				t.Error(err)
			}

			if err := stored.apply(decoded); err != nil {
				t.Error(err)
			}
		},
	)
	if allocations != 0 {
		t.Errorf("a known record allocates %.0f objects, want 0", allocations)
	}
}
