package codestore

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

type expectedRow struct {
	path   string
	offset int64
	cells  [2]uint32
}

// TestRowTableMatchesMap changes more rows than one page has, and compares the
// table with a map after the changes.
func TestRowTableMatchesMap(t *testing.T) {
	t.Parallel()

	source := rand.New(rand.NewPCG(1, 2))
	table := newRowTable(2)
	expected := map[string]expectedRow{}

	for step := range 3 * pageItems {
		id := fmt.Sprintf("row-%d", source.IntN(2*pageItems))
		if source.IntN(4) == 0 {
			table.remove(id)
			delete(expected, id)

			continue
		}

		content := expectedRow{
			path:   fmt.Sprintf("folder/%d", source.IntN(1000)),
			offset: int64(step),
			cells:  [2]uint32{source.Uint32(), source.Uint32()},
		}
		record := emptyRecord(recordUpsert, id)
		record.relativePath = content.path
		record.dataOffset = content.offset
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
		position, found := table.find(id)
		if !found {
			t.Fatalf("row %s is missing", id)
		}

		got := expectedRow{
			path:   table.path(position),
			offset: table.rows.at(position).dataOffset,
			cells:  [2]uint32{table.cell(position, 0), table.cell(position, 1)},
		}
		if got != want || table.id(position) != id || table.cell(position, 2) != 0 ||
			table.codes.at(position)[0] != uint64(want.offset) {
			t.Fatalf("row %s = %+v, want %+v", id, got, want)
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
