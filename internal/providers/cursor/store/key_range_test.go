package cursorstore

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
)

// scanKeyRangeByCopy reads a key range the way the store read it before the
// BLOB cast. Scan copies each value into a new slice.
func scanKeyRangeByCopy(t *testing.T, db *sql.DB, bounds keyRange) []KVRow {
	t.Helper()

	rows, err := db.QueryContext(
		t.Context(),
		"SELECT rowid, key, value FROM cursorDiskKV WHERE key >= ? AND key < ? ORDER BY key",
		bounds.Lower,
		bounds.Upper,
	)
	if err != nil {
		t.Fatalf("query key range: %v", err)
	}

	defer func() { _ = rows.Close() }()

	out := make([]KVRow, 0)

	for rows.Next() {
		var row KVRow
		if err := rows.Scan(&row.RowID, &row.Key, &row.Value); err != nil {
			t.Fatalf("scan key range: %v", err)
		}

		out = append(out, row)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("iterate key range: %v", err)
	}

	return out
}

func TestKeyRangeReadsKeepEveryValueType(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.vscdb")
	db, err := sql.Open("sqlite3", "file:"+path)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	large := bytes.Repeat([]byte("large value "), 10_000)
	values := []struct {
		key   string
		value any
	}{
		{"composerData:a-text", `{"composerId":"a","name":"Text é 漢字"}`},
		{"composerData:b-blob", []byte(`{"composerId":"b","name":"Blob"}`)},
		{"composerData:c-null", nil},
		{"composerData:d-invalid", `{"composerId":`},
		{"composerData:e-binary", []byte{0xFF, 0x00, 0xFE}},
		{"composerData:f-nul", "before\x00after"},
		{"composerData:g-empty-text", ""},
		{"composerData:h-empty-blob", []byte{}},
		{"composerData:i-integer", 1234567890123},
		{"composerData:j-large", large},
		{"other:key", "outside the range"},
	}

	if _, err := db.ExecContext(
		t.Context(),
		"CREATE TABLE cursorDiskKV(key TEXT UNIQUE, value BLOB)",
	); err != nil {
		t.Fatalf("create table: %v", err)
	}

	for _, row := range values {
		if _, err := db.ExecContext(
			t.Context(),
			"INSERT INTO cursorDiskKV(key, value) VALUES (?, ?)",
			row.key,
			row.value,
		); err != nil {
			t.Fatalf("insert %s: %v", row.key, err)
		}
	}

	bounds := keyRangeForPrefix(composerDataKeyPrefix)
	want := scanKeyRangeByCopy(t, db, bounds)
	if len(want) != len(values)-1 {
		t.Fatalf("reference read returned %d rows, want %d", len(want), len(values)-1)
	}

	kept, err := readKVRowsInKeyRange(t.Context(), db, KVTableCursorDiskKV, bounds, "")
	if err != nil {
		t.Fatalf("readKVRowsInKeyRange returned error: %v", err)
	}

	if !reflect.DeepEqual(kept, want) {
		t.Fatalf("kept rows = %+v, want %+v", kept, want)
	}

	position := 0
	err = forEachKVRowInKeyRange(
		t.Context(),
		db,
		KVTableCursorDiskKV,
		bounds,
		"",
		func(row KVRow) error {
			if !reflect.DeepEqual(row, want[position]) {
				t.Errorf("visited row %d = %+v, want %+v", position, row, want[position])
			}

			position++

			return nil
		},
	)
	if err != nil || position != len(want) {
		t.Fatalf("visited %d rows with error %v, want %d rows", position, err, len(want))
	}
}
