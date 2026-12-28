package codestore

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"goodkind.io/lm-semantic-search/collection"
)

const selectorColumn = "item"

// selectorCollection has rows with each combination of a path and an item
// cell. The first cell is absent and the second cell is null.
func selectorCollection(
	t *testing.T,
	columnType collection.ScalarType,
	paths []string,
	items []collection.ScalarValue,
) *codeCollection {
	t.Helper()

	stored := new(codeCollection)
	stored.table = newRowTable(1)
	stored.setDeclaration(collection.Declaration{
		ItemIDColumn: selectorColumn,
		Scalars: []collection.ScalarColumn{
			{Name: selectorColumn, Type: columnType, Nullable: true, MaxLength: 0},
		},
	})

	cells := [][]storedCell{nil, {{column: 0, value: nullScalar(columnType)}}}

	for _, item := range items {
		cells = append(cells, []storedCell{{column: 0, value: item}})
	}

	for number, path := range paths {
		for choice := range cells {
			record := emptyRecord(recordUpsert, fmt.Appendf(nil, "row-%d-%d", number, choice))
			record.relativePath = []byte(path)
			record.cells = cells[choice]

			if err := stored.apply(record); err != nil {
				t.Fatal(err)
			}
		}
	}

	return stored
}

// requireSelection compares the selector with a direct check of each row.
func requireSelection(
	t *testing.T,
	stored *codeCollection,
	column string,
	items []string,
	prefixes []string,
) int {
	t.Helper()

	selected := stored.itemSelector(column, items, prefixes)
	count := 0

	for position := range stored.table.count() {
		want := false

		if column == selectorColumn {
			cell := stored.cell(
				position,
				collection.ScalarColumn{Name: column, Type: "", Nullable: true, MaxLength: 0},
			)
			want = cell.State == collection.ScalarCellValue &&
				slices.Contains(items, cell.Value.String)
		}

		path := stored.table.path(position)

		for _, prefix := range prefixes {
			want = want || (prefix != "" && strings.HasPrefix(path, prefix))
		}

		if got := selected(position); got != want {
			t.Fatalf(
				"items %q and prefixes %q select row %s with path %q: %v, want %v",
				items,
				prefixes,
				stored.table.id(position),
				path,
				got,
				want,
			)
		}

		if want {
			count++
		}
	}

	return count
}

func TestItemSelectorChecksItemsAndPrefixes(t *testing.T) {
	t.Parallel()

	paths := []string{"", "a", "a/b", "a/b/1", "a/b/10", "a/c", "ab", "b/1", "conv/x/1"}
	items := []collection.ScalarValue{
		collection.StringScalar(""),
		collection.StringScalar("first"),
		collection.StringScalar("second"),
	}
	stored := selectorCollection(t, collection.ScalarTypeString, paths, items)
	cells := len(items) + 2

	cases := map[string]struct {
		column   string
		items    []string
		prefixes []string
		want     int
	}{
		"nothing requested": {column: selectorColumn, items: nil, prefixes: nil, want: 0},
		"requested item": {
			column:   selectorColumn,
			items:    []string{"first"},
			prefixes: nil,
			want:     len(paths),
		},
		"duplicate items": {
			column:   selectorColumn,
			items:    []string{"first", "first", "second"},
			prefixes: nil,
			want:     2 * len(paths),
		},
		"empty item": {
			column:   selectorColumn,
			items:    []string{""},
			prefixes: nil,
			want:     len(paths),
		},
		"unknown item": {
			column:   selectorColumn,
			items:    []string{"third"},
			prefixes: nil,
			want:     0,
		},
		"undeclared column": {
			column:   "other",
			items:    []string{"first", ""},
			prefixes: nil,
			want:     0,
		},
		"undeclared with prefix": {
			column:   "other",
			items:    []string{"first"},
			prefixes: []string{"b/"},
			want:     cells,
		},
		"empty prefix": {
			column:   selectorColumn,
			items:    nil,
			prefixes: []string{""},
			want:     0,
		},
		"path equals prefix": {
			column:   selectorColumn,
			items:    nil,
			prefixes: []string{"a/b/1"},
			want:     2 * cells,
		},
		"nested prefixes": {
			column:   selectorColumn,
			items:    nil,
			prefixes: []string{"a/b/1", "a/b", "", "a/b/"},
			want:     3 * cells,
		},
		"duplicate prefixes": {
			column:   selectorColumn,
			items:    nil,
			prefixes: []string{"a/c", "a/c"},
			want:     cells,
		},
		"prefix after all paths": {
			column:   selectorColumn,
			items:    nil,
			prefixes: []string{"z"},
			want:     0,
		},
		"item and prefix": {
			column:   selectorColumn,
			items:    []string{"first"},
			prefixes: []string{"b/"},
			want:     len(paths) + cells - 1,
		},
	}
	for name, testCase := range cases {
		t.Run(
			name,
			func(t *testing.T) {
				t.Parallel()

				got := requireSelection(
					t,
					stored,
					testCase.column,
					testCase.items,
					testCase.prefixes,
				)
				if got != testCase.want {
					t.Errorf("the request selects %d rows, want %d", got, testCase.want)
				}
			},
		)
	}
}

// TestItemSelectorUsesEmptyTextForOtherTypes keeps the result for an item
// column that does not store texts.
func TestItemSelectorUsesEmptyTextForOtherTypes(t *testing.T) {
	t.Parallel()

	items := []collection.ScalarValue{collection.Int64Scalar(0), collection.Int64Scalar(5)}
	stored := selectorCollection(t, collection.ScalarTypeInt64, []string{"a", "b"}, items)

	if got := requireSelection(t, stored, selectorColumn, []string{""}, nil); got != 4 {
		t.Errorf("the empty item selects %d rows, want 4", got)
	}

	if got := requireSelection(t, stored, selectorColumn, []string{"5"}, nil); got != 0 {
		t.Errorf("the item 5 selects %d rows, want 0", got)
	}
}

// TestItemSelectorMatchesDirectCheck uses random short texts. Many of them are
// equal, nested, or empty.
func TestItemSelectorMatchesDirectCheck(t *testing.T) {
	t.Parallel()

	source := rand.New(rand.NewPCG(9, 10))
	texts := func(count int) []string {
		result := make([]string, 0, count)

		for range count {
			text := make([]byte, source.IntN(5))
			for index := range text {
				text[index] = "ab/\xff"[source.IntN(4)]
			}

			result = append(result, string(text))
		}

		return result
	}

	for range 300 {
		items := make([]collection.ScalarValue, 0)

		for _, text := range texts(4) {
			items = append(items, collection.StringScalar(text))
		}

		stored := selectorCollection(t, collection.ScalarTypeString, texts(30), items)
		requireSelection(t, stored, selectorColumn, texts(source.IntN(4)), texts(source.IntN(8)))
	}
}
