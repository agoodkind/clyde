package codestore

import "math"

// cellWidth is the number of bytes that a column uses for each cell.
type cellWidth uint8

const (
	oneByteCells  cellWidth = 1
	twoByteCells  cellWidth = 2
	fourByteCells cellWidth = 4
)

// cellColumn stores one dictionary ID for each row. Only the list of the
// current width has values.
type cellColumn struct {
	width cellWidth
	bytes paged[uint8]
	pairs paged[uint16]
	words paged[uint32]
}

// newCellColumn returns a column with an empty cell for each existing row.
func newCellColumn(rows int) *cellColumn {
	column := &cellColumn{
		width: oneByteCells,
		bytes: paged[uint8]{pages: nil, length: 0},
		pairs: paged[uint16]{pages: nil, length: 0},
		words: paged[uint32]{pages: nil, length: 0},
	}

	for range rows {
		column.bytes.add(0)
	}

	return column
}

func (column *cellColumn) get(position int) uint32 {
	switch column.width {
	case oneByteCells:
		return uint32(*column.bytes.at(position))
	case twoByteCells:
		return uint32(*column.pairs.at(position))
	case fourByteCells:
	}

	return *column.words.at(position)
}

// set changes an existing cell. It widens the column when the ID needs more
// bytes.
func (column *cellColumn) set(position int, cell uint32) {
	column.fit(cell)

	switch column.width {
	case oneByteCells:
		*column.bytes.at(position) = uint8(cell & math.MaxUint8)
	case twoByteCells:
		*column.pairs.at(position) = uint16(cell & math.MaxUint16)
	case fourByteCells:
		*column.words.at(position) = cell
	}
}

// add appends a cell. It widens the column when the ID needs more bytes.
func (column *cellColumn) add(cell uint32) {
	column.fit(cell)

	switch column.width {
	case oneByteCells:
		column.bytes.add(uint8(cell & math.MaxUint8))
	case twoByteCells:
		column.pairs.add(uint16(cell & math.MaxUint16))
	case fourByteCells:
		column.words.add(cell)
	}
}

func (column *cellColumn) truncate(length int) {
	switch column.width {
	case oneByteCells:
		column.bytes.truncate(length)
	case twoByteCells:
		column.pairs.truncate(length)
	case fourByteCells:
		column.words.truncate(length)
	}
}

// fit widens the column to the smallest width that can store the ID. A
// dictionary numbers its values in order. The largest ID in a column thus
// shows the size of the dictionary.
func (column *cellColumn) fit(cell uint32) {
	if column.width == oneByteCells && cell > math.MaxUint8 {
		moveCells(&column.pairs, &column.bytes)
		column.width = twoByteCells
	}

	if column.width == twoByteCells && cell > math.MaxUint16 {
		moveCells(&column.words, &column.pairs)
		column.width = fourByteCells
	}
}

// moveCells releases each old page after its copy. The garbage collector can
// then reuse that memory for the next pages.
func moveCells[To uint16 | uint32, From uint8 | uint16](target *paged[To], source *paged[From]) {
	for number, page := range source.pages {
		wider := make([]To, pageItems)

		for index, cell := range page {
			wider[index] = To(cell)
		}

		target.pages = append(target.pages, wider)
		source.pages[number] = nil
	}

	target.length = source.length
	source.pages = nil
	source.length = 0
}
