package codestore

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"unsafe"
)

type expectedRow struct {
	path   string
	offset int64
	length int64
	split  bool
	cells  [2]uint32
}

// TestRowTableMatchesMap changes more rows than one page has, and compares the
// table with a map after the changes.
func TestRowTableMatchesMap(t *testing.T) {
	t.Parallel()

	source := rand.New(rand.NewPCG(1, 2))
	lengths := []int64{0, 1, 500, 1<<31 - 2, 1<<31 - 1, 1 << 31, 1<<31 + 1, 1 << 40}
	table := newRowTable(2)
	expected := map[string]expectedRow{}

	for step := range 3 * pageItems {
		id := fmt.Sprintf("row-%d", source.IntN(2*pageItems))
		if source.IntN(4) == 0 {
			table.remove([]byte(id))
			delete(expected, id)

			continue
		}

		content := expectedRow{
			path:   fmt.Sprintf("folder/%d", source.IntN(1000)),
			offset: int64(step),
			length: lengths[source.IntN(len(lengths))],
			split:  source.IntN(2) == 0,
			cells:  [2]uint32{source.Uint32(), source.Uint32()},
		}
		record := emptyRecord(recordUpsert, []byte(id))
		record.relativePath = []byte(content.path)
		record.dataOffset = content.offset
		record.dataLength = content.length
		record.splitRecorded = content.split
		record.code[0] = uint64(step)

		_, existed := expected[id]
		if replaced, err := table.put(record, content.cells[:]); err != nil || replaced != existed {
			t.Fatalf("put = %v, %v; want %v", replaced, err, existed)
		}

		expected[id] = content
	}

	table.widen(3)

	if table.count() != len(expected) || table.count() <= pageItems {
		t.Fatalf("table has %d rows, want %d and more than one page", table.count(), len(expected))
	}

	for id, want := range expected {
		position, found := table.find([]byte(id))
		if !found {
			t.Fatalf("row %s is missing", id)
		}

		got := expectedRow{
			path:   table.path(position),
			offset: table.rows.at(position).dataOffset,
			length: table.dataLength(position),
			split:  table.splitRecorded(position),
			cells:  [2]uint32{table.cell(position, 0), table.cell(position, 1)},
		}
		if got != want || table.id(position) != id || table.cell(position, 2) != 0 ||
			table.codes.at(position)[0] != uint64(want.offset) {
			t.Fatalf("row %s = %+v, want %+v", id, got, want)
		}
	}
}

// TestRowTableKeepsDataLengths replaces, moves, and removes rows with lengths
// at the limit of the row field.
func TestRowTableKeepsDataLengths(t *testing.T) {
	t.Parallel()

	if size := unsafe.Sizeof(row{}); size != 24 {
		t.Errorf("a row uses %d bytes, want 24", size)
	}

	lengths := []int64{0, 1<<31 - 1, 1 << 31, 1 << 40}
	table := newRowTable(0)
	put := func(id string, length int64, split bool) {
		t.Helper()

		record := emptyRecord(recordUpsert, []byte(id))
		record.dataLength = length
		record.splitRecorded = split

		if _, err := table.put(record, nil); err != nil {
			t.Fatal(err)
		}
	}
	require := func(id string, length int64, split bool) {
		t.Helper()

		position, found := table.find([]byte(id))
		if !found || table.dataLength(position) != length ||
			table.splitRecorded(position) != split {
			t.Errorf("row %s does not have length %d and split %v", id, length, split)
		}
	}

	for _, first := range lengths {
		for _, second := range lengths {
			for _, split := range []bool{false, true} {
				put("moved", second, split)
				put("removed", first, !split)
				require("removed", first, !split)
				put("removed", second, split)
				require("removed", second, split)
				put("last", first, split)
				table.remove([]byte("removed"))
				require("last", first, split)
				require("moved", second, split)
				table.remove([]byte("moved"))
				require("last", first, split)
				table.remove([]byte("last"))

				if table.count() != 0 || len(table.longLengths) != 0 {
					t.Fatalf(
						"the table keeps %d rows and %d long lengths",
						table.count(),
						len(table.longLengths),
					)
				}
			}
		}
	}
}

func TestTextTableKeepsTextsAcrossBlocks(t *testing.T) {
	t.Parallel()

	table := newTextTable()
	texts := []string{
		"",
		strings.Repeat("a", placeMask),
		"b",
		"",
		strings.Repeat("c", textBlockBytes/2),
		strings.Repeat("d", textBlockBytes/2),
		"b",
	}

	for _, text := range texts {
		number, err := table.intern([]byte(text))
		if err != nil {
			t.Fatal(err)
		}

		if table.text(number) != text {
			t.Errorf("text of %d bytes changed", len(text))
		}
	}

	if table.places.length != 5 {
		t.Errorf("table has %d different texts, want 5", table.places.length)
	}

	if _, err := table.intern([]byte(strings.Repeat("e", textBlockBytes))); err == nil {
		t.Error("the table accepted a text that does not fit")
	}
}
