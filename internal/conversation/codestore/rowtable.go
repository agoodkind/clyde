package codestore

import "goodkind.io/clyde/internal/conversation/staticembed"

const (
	// splitFlag is the top bit of row.length.
	splitFlag = 1 << 31
	// longLength in the other bits marks a length that rowTable.longLengths has.
	longLength = splitFlag - 1
)

// row has numbers instead of texts. The garbage collector does not scan it.
type row struct {
	dataOffset   int64
	id           uint32
	relativePath uint32
	splitPart    int32
	// length has the split flag and the number of data bytes.
	length uint32
}

// rowTable stores the rows of a collection.
type rowTable struct {
	ids   *textTable
	paths *textTable
	rows  paged[row]
	codes paged[staticembed.Code]
	// columns has the dictionary IDs of the rows, one list for each column.
	columns []*cellColumn
	// longLengths has the data lengths that do not fit in a row. Its keys are
	// the numbers in ids.
	longLengths map[uint32]int64
	// positions has the position plus one for each number in ids. Zero marks a
	// deleted row.
	positions paged[uint32]
}

func newRowTable(columns int) *rowTable {
	table := &rowTable{
		ids:         newTextTable(),
		paths:       newTextTable(),
		rows:        paged[row]{pages: nil, length: 0},
		codes:       paged[staticembed.Code]{pages: nil, length: 0},
		columns:     nil,
		longLengths: make(map[uint32]int64),
		positions:   paged[uint32]{pages: nil, length: 0},
	}
	table.widen(columns)

	return table
}

func (table *rowTable) count() int {
	return table.rows.length
}

func (table *rowTable) id(position int) string {
	return table.ids.text(table.rows.at(position).id)
}

// compareIDs orders two rows by the bytes of their IDs.
func (table *rowTable) compareIDs(left int, right int) int {
	return table.ids.compare(table.rows.at(left).id, table.rows.at(right).id)
}

func (table *rowTable) path(position int) string {
	return table.paths.text(table.rows.at(position).relativePath)
}

func (table *rowTable) cell(position int, column int) uint32 {
	return table.columns[column].get(position)
}

func (table *rowTable) splitRecorded(position int) bool {
	return table.rows.at(position).length&splitFlag != 0
}

func (table *rowTable) dataLength(position int) int64 {
	current := table.rows.at(position)
	if length := current.length & longLength; length != longLength {
		return int64(length)
	}

	return table.longLengths[current.id]
}

// packLength returns the length field for the row with this ID number. It
// saves a long length in longLengths and removes the earlier one.
func (table *rowTable) packLength(number uint32, length int64, splitRecorded bool) uint32 {
	delete(table.longLengths, number)

	packed := uint32(longLength)
	if length >= 0 && length < longLength {
		packed = uint32(length)
	} else {
		table.longLengths[number] = length
	}

	if splitRecorded {
		packed |= splitFlag
	}

	return packed
}

func (table *rowTable) find(id string) (int, bool) {
	number, found := table.ids.find([]byte(id))
	if !found {
		return 0, false
	}

	saved := *table.positions.at(int(number))

	return int(saved) - 1, saved != 0
}

// put replaces the row with the same ID or adds a row. It reports whether it
// replaced a row.
func (table *rowTable) put(record rowRecord, cells []uint32) (bool, error) {
	path, err := table.paths.intern([]byte(record.relativePath))
	if err != nil {
		return false, err
	}

	number, err := table.ids.intern([]byte(record.id))
	if err != nil {
		return false, err
	}

	if table.positions.length < table.ids.places.length {
		table.positions.add(0)
	}

	content := row{
		dataOffset:   record.dataOffset,
		id:           number,
		relativePath: path,
		splitPart:    record.splitPart,
		length:       table.packLength(number, record.dataLength, record.splitRecorded),
	}
	if saved := *table.positions.at(int(number)); saved != 0 {
		position := int(saved) - 1
		*table.rows.at(position) = content
		*table.codes.at(position) = record.code

		for column, cell := range cells {
			table.columns[column].set(position, cell)
		}

		return true, nil
	}

	position, err := table.rows.nextNumber()
	if err != nil {
		return false, err
	}

	table.rows.add(content)
	table.codes.add(record.code)

	for column, cell := range cells {
		table.columns[column].add(cell)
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

	number := table.rows.at(position).id
	removed := table.positions.at(int(number))
	saved := *removed
	*removed = 0

	delete(table.longLengths, number)

	last := table.rows.length - 1
	if position != last {
		*table.rows.at(position) = *table.rows.at(last)
		*table.codes.at(position) = *table.codes.at(last)

		for _, column := range table.columns {
			column.set(position, column.get(last))
		}

		*table.positions.at(int(table.rows.at(position).id)) = saved
	}

	table.rows.truncate(last)
	table.codes.truncate(last)

	for _, column := range table.columns {
		column.truncate(last)
	}
}

// widen adds columns with empty cells until the table has the given number.
func (table *rowTable) widen(columns int) {
	for len(table.columns) < columns {
		table.columns = append(table.columns, newCellColumn(table.rows.length))
	}
}
