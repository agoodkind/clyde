package codestore

import (
	"slices"
	"strings"
)

// itemSelector selects a row by its item ID or by a nonempty path prefix. It
// checks each different item ID and each different path once. The returned
// function reads only numbers.
func (stored *codeCollection) itemSelector(
	itemColumn string,
	itemIDs []string,
	prefixes []string,
) func(position int) bool {
	paths := stored.selectPaths(prefixes)
	rows := &stored.table.rows

	column, declared := stored.columnIndex[itemColumn]
	if !declared {
		return func(position int) bool { return paths.has(rows.at(position).relativePath) }
	}

	items := stored.dictionaries[column].selectTexts(itemIDs)
	cells := stored.table.columns[column]

	return func(position int) bool {
		return items.has(cells.get(position)) || paths.has(rows.at(position).relativePath)
	}
}

// selectPaths returns the numbers of the paths that start with a prefix.
func (stored *codeCollection) selectPaths(prefixes []string) *bitSet {
	selected := new(bitSet)

	needed := neededPrefixes(prefixes)
	if len(needed) == 0 {
		return selected
	}

	paths := stored.table.paths
	for number := uint32(0); int(number) < paths.places.length; number++ {
		if startsWithAny(paths.text(number), needed) {
			selected.add(number)
		}
	}

	return selected
}

// neededPrefixes returns the prefixes in order. An empty prefix selects no
// path. A prefix that starts with another prefix selects no additional path.
func neededPrefixes(prefixes []string) []string {
	needed := make([]string, 0, len(prefixes))

	for _, prefix := range slices.Sorted(slices.Values(prefixes)) {
		if prefix == "" {
			continue
		}

		if last := len(needed) - 1; last >= 0 && strings.HasPrefix(prefix, needed[last]) {
			continue
		}

		needed = append(needed, prefix)
	}

	return needed
}

// startsWithAny needs the result of neededPrefixes. Every text between a
// prefix and a path that starts with it also starts with that prefix. Only the
// last prefix that is not after the path can match.
func startsWithAny(path string, needed []string) bool {
	index, equal := slices.BinarySearch(needed, path)

	return equal || (index > 0 && strings.HasPrefix(path, needed[index-1]))
}
