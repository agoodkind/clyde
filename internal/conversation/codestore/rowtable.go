package codestore

import "goodkind.io/clyde/internal/conversation/staticembed"

// row has numbers instead of texts. The garbage collector does not scan it.
type row struct {
	id            uint32
	relativePath  uint32
	splitPart     int32
	splitRecorded bool
	dataOffset    int64
	dataLength    int64
}

// rowTable stores the rows of a collection.
type rowTable struct {
	ids   *textTable
	paths *textTable
	rows  paged[row]
	codes paged[staticembed.Code]
	// cells has one dictionary ID for each column of each row.
	cells   paged[uint32]
	columns int
	// positions has the position plus one for each number in ids. Zero marks a
	// deleted row.
	positions paged[uint32]
}

func newRowTable(columns int) *rowTable {
	return &rowTable{
		ids:       newTextTable(),
		paths:     newTextTable(),
		rows:      paged[row]{pages: nil, length: 0},
		codes:     paged[staticembed.Code]{pages: nil, length: 0},
		cells:     paged[uint32]{pages: nil, length: 0},
		columns:   columns,
		positions: paged[uint32]{pages: nil, length: 0},
	}
}

func (table *rowTable) count() int {
	return table.rows.length
}

func (table *rowTable) id(position int) string {
	return table.ids.text(table.rows.at(position).id)
}

func (table *rowTable) path(position int) string {
	return table.paths.text(table.rows.at(position).relativePath)
}

func (table *rowTable) cell(position int, column int) uint32 {
	return *table.cells.at(position*table.columns + column)
}

func (table *rowTable) find(id string) (int, bool) {
	number, found := table.ids.find(id)
	if !found {
		return 0, false
	}

	saved := *table.positions.at(int(number))

	return int(saved) - 1, saved != 0
}

// put replaces the row with the same ID or adds a row. It reports whether it
// replaced a row.
func (table *rowTable) put(record rowRecord, cells []uint32) (bool, error) {
	path, err := table.paths.intern(record.relativePath)
	if err != nil {
		return false, err
	}

	number, err := table.ids.intern(record.id)
	if err != nil {
		return false, err
	}

	if table.positions.length < table.ids.places.length {
		table.positions.add(0)
	}

	content := row{
		id:            number,
		relativePath:  path,
		splitPart:     record.splitPart,
		splitRecorded: record.splitRecorded,
		dataOffset:    record.dataOffset,
		dataLength:    record.dataLength,
	}
	if saved := *table.positions.at(int(number)); saved != 0 {
		position := int(saved) - 1
		*table.rows.at(position) = content
		*table.codes.at(position) = record.code

		for column, cell := range cells {
			*table.cells.at(position*table.columns + column) = cell
		}

		return true, nil
	}

	position, err := table.rows.nextNumber()
	if err != nil {
		return false, err
	}

	table.rows.add(content)
	table.codes.add(record.code)

	for _, cell := range cells {
		table.cells.add(cell)
	}

	*table.positions.at(int(number)) = position + 1

	return false, nil
}

// remove moves the last row to the position of the removed row.
func (table *rowTable) remove(id string) {
	position, found := table.find(id)
	if !found {
		return
	}

	removed := table.positions.at(int(table.rows.at(position).id))
	saved := *removed
	*removed = 0

	last := table.rows.length - 1
	if position != last {
		*table.rows.at(position) = *table.rows.at(last)
		*table.codes.at(position) = *table.codes.at(last)

		for column := range table.columns {
			*table.cells.at(position*table.columns + column) = table.cell(last, column)
		}

		*table.positions.at(int(table.rows.at(position).id)) = saved
	}

	table.rows.truncate(last)
	table.codes.truncate(last)
	table.cells.truncate(last * table.columns)
}

// widen adds empty cells for new columns at the end of each row.
func (table *rowTable) widen(columns int) {
	previous, width := table.cells, table.columns
	table.cells = paged[uint32]{pages: nil, length: 0}
	table.columns = columns

	for position := range table.rows.length {
		for column := range columns {
			cell := uint32(0)
			if column < width {
				cell = *previous.at(position*width + column)
			}

			table.cells.add(cell)
		}
	}
}
