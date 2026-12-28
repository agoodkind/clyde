package codestore

import (
	"math/rand/v2"
	"slices"
	"testing"
)

func requireCells(t *testing.T, column *cellColumn, width cellWidth, want []uint32) {
	t.Helper()
	if column.width != width {
		t.Fatalf("the column uses %d bytes for each cell, want %d", column.width, width)
	}

	for position, cell := range want {
		if got := column.get(position); got != cell {
			t.Fatalf("cell %d = %d, want %d", position, got, cell)
		}
	}
}

// TestCellColumnWidensAtDictionaryLimits adds one new ID at a time, as a
// dictionary does, and checks the width and all cells at each limit.
func TestCellColumnWidensAtDictionaryLimits(t *testing.T) {
	t.Parallel()

	column := newCellColumn(0)
	want := make([]uint32, 0, 65538)
	widths := map[uint32]cellWidth{
		254:   oneByteCells,
		255:   oneByteCells,
		256:   twoByteCells,
		65535: twoByteCells,
		65536: fourByteCells,
		65537: fourByteCells,
	}

	for id := range uint32(65538) {
		column.add(id)
		want = append(want, id)

		if width, checked := widths[id]; checked {
			requireCells(t, column, width, want)
		}
	}
}

// TestCellColumnWidensOnReplacement changes one cell of a full page to an ID
// at each limit.
func TestCellColumnWidensOnReplacement(t *testing.T) {
	t.Parallel()

	cases := map[uint32]cellWidth{
		255:        oneByteCells,
		256:        twoByteCells,
		65535:      twoByteCells,
		65536:      fourByteCells,
		4294967295: fourByteCells,
	}
	for id, width := range cases {
		column := newCellColumn(pageItems + 1)
		want := make([]uint32, pageItems+1)

		column.set(pageItems, 7)
		column.set(3, id)
		want[pageItems], want[3] = 7, id
		requireCells(t, column, width, want)
	}
}

// TestCellColumnMatchesSlice makes random changes with larger and larger IDs
// and compares the column with a slice.
func TestCellColumnMatchesSlice(t *testing.T) {
	t.Parallel()

	source := rand.New(rand.NewPCG(3, 4))
	column := newCellColumn(0)
	want := make([]uint32, 0)

	for step := range uint32(4 * pageItems) {
		id := source.Uint32N(step + 1)

		switch choice := source.IntN(8); {
		case choice == 0 && len(want) > 0:
			want = want[:len(want)-1]
			column.truncate(len(want))
		case choice <= 2 && len(want) > 0:
			position := source.IntN(len(want))
			want[position] = id
			column.set(position, id)
		default:
			want = append(want, id)
			column.add(id)
		}
	}

	if slices.Max(want) <= 65535 || len(want) <= pageItems {
		t.Fatalf("the test has %d cells and does not use each width", len(want))
	}

	requireCells(t, column, fourByteCells, want)
}
