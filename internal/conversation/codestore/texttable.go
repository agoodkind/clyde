package codestore

import (
	"errors"
	"hash/maphash"
	"strings"
)

const (
	textBlockBytes = 1024 * 1024
	// A place has the block number, the offset, and the length of a text. The
	// offset and the length use placeBits each.
	placeBits = 20
	placeMask = textBlockBytes - 1
)

var errTextTooLong = errors.New("a row ID or path is longer than one text block")

// textTable stores each different text once and identifies it by a number. A
// few large blocks replace one object for each text. It keeps the text of a
// deleted row until Clyde loads the collection again.
type textTable struct {
	seed   maphash.Seed
	blocks []*strings.Builder
	places paged[uint64]
	index  slotIndex
}

func newTextTable() *textTable {
	return &textTable{
		seed:   maphash.MakeSeed(),
		blocks: nil,
		places: paged[uint64]{pages: nil, length: 0},
		index:  slotIndex{slots: nil, used: 0},
	}
}

// text returns a part of a block without a copy. A block never changes the
// bytes that it already has.
func (table *textTable) text(number uint32) string {
	place := *table.places.at(int(number))
	length := place & placeMask
	offset := (place >> placeBits) & placeMask
	block := table.blocks[place>>(placeBits+placeBits)].String()

	return block[offset : offset+length]
}

func (table *textTable) find(text string) (uint32, bool) {
	return table.index.find(
		maphash.String(table.seed, text),
		func(number uint32) bool { return table.text(number) == text },
	)
}

func (table *textTable) intern(text string) (uint32, error) {
	if number, found := table.find(text); found {
		return number, nil
	}

	number, err := table.places.nextNumber()
	if err != nil {
		return 0, err
	}

	if len(text) > placeMask {
		return 0, errTextTooLong
	}

	block := table.blockFor(len(text))
	place := (uint64(len(table.blocks))-1)<<(placeBits+placeBits) | uint64(len(text))
	// An empty text can follow a full block, and any offset is correct for it.
	place |= (uint64(len(block.String())) & placeMask) << placeBits

	block.WriteString(text)

	table.places.add(place)
	table.index.add(
		maphash.String(table.seed, text),
		number,
		func(saved uint32) uint64 { return maphash.String(table.seed, table.text(saved)) },
	)

	return number, nil
}

func (table *textTable) blockFor(length int) *strings.Builder {
	if last := len(table.blocks) - 1; last >= 0 &&
		table.blocks[last].Len()+length <= textBlockBytes {
		return table.blocks[last]
	}

	block := new(strings.Builder)
	block.Grow(textBlockBytes)
	table.blocks = append(table.blocks, block)

	return block
}
