package codestore

import (
	"cmp"
	"encoding/binary"
	"encoding/hex"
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

	// packedDigits is the number of hexadecimal digits in one uint64.
	packedDigits  = 16
	digitBits     = 4
	firstLetter   = 10
	packedBytes   = packedDigits / 2
	textStackSize = 64
)

var errTextTooLong = errors.New("a row ID or path is longer than one text block")

// textTable stores each different text once and identifies it by a number. A
// few large blocks replace one object for each text. It keeps the text of a
// deleted row until Clyde loads the collection again.
//
// The table packs a text that has the learned prefix and then 16 lowercase
// hexadecimal digits. It stores only the value of the digits, and the text
// does not use a block.
type textTable struct {
	seed   maphash.Seed
	blocks []*strings.Builder
	// prefix comes from the first text that ends with 16 lowercase
	// hexadecimal digits. It can be empty.
	prefix  string
	learned bool
	// places has the digits of a packed text and the place of another text.
	places paged[uint64]
	packed bitSet
	index  slotIndex
}

func newTextTable() *textTable {
	return &textTable{
		seed:    maphash.MakeSeed(),
		blocks:  nil,
		prefix:  "",
		learned: false,
		places:  paged[uint64]{pages: nil, length: 0},
		packed:  nil,
		index:   slotIndex{slots: nil, used: 0},
	}
}

// text returns a part of a block without a copy. A block never changes the
// bytes that it already has. A packed text needs a new string.
func (table *textTable) text(number uint32) string {
	place := *table.places.at(int(number))
	if table.packed.has(number) {
		var buffer [textStackSize]byte

		return string(table.appendPacked(buffer[:0], place))
	}

	length := place & placeMask
	offset := (place >> placeBits) & placeMask
	block := table.blocks[place>>(placeBits+placeBits)].String()

	return block[offset : offset+length]
}

func (table *textTable) appendPacked(buffer []byte, digits uint64) []byte {
	var raw [packedBytes]byte
	binary.BigEndian.PutUint64(raw[:], digits)

	return hex.AppendEncode(append(buffer, table.prefix...), raw[:])
}

// compare orders two texts by their bytes, as [strings.Compare] does. The
// digits of two packed texts have the order of their values.
func (table *textTable) compare(left uint32, right uint32) int {
	leftPlace, rightPlace := *table.places.at(int(left)), *table.places.at(int(right))

	switch leftPacked, rightPacked := table.packed.has(left), table.packed.has(right); {
	case leftPacked && rightPacked:
		return cmp.Compare(leftPlace, rightPlace)
	case leftPacked:
		return table.comparePacked(leftPlace, table.text(right))
	case rightPacked:
		return -table.comparePacked(rightPlace, table.text(left))
	default:
		return strings.Compare(table.text(left), table.text(right))
	}
}

func (table *textTable) comparePacked(digits uint64, other string) int {
	var buffer [textStackSize]byte
	text := table.appendPacked(buffer[:0], digits)

	// These comparisons do not copy the bytes.
	switch {
	case string(text) < other:
		return -1
	case string(text) > other:
		return 1
	default:
		return 0
	}
}

func (table *textTable) find(text []byte) (uint32, bool) {
	if digits, packs := table.pack(text); packs {
		return table.index.find(
			maphash.Comparable(table.seed, digits),
			func(number uint32) bool {
				return table.packed.has(number) && *table.places.at(int(number)) == digits
			},
		)
	}

	return table.index.find(
		maphash.Bytes(table.seed, text),
		func(number uint32) bool {
			return !table.packed.has(number) && table.text(number) == string(text)
		},
	)
}

// intern does not keep the bytes of the text.
func (table *textTable) intern(text []byte) (uint32, error) {
	if len(text) > placeMask {
		return 0, errTextTooLong
	}

	table.learn(text)

	if number, found := table.find(text); found {
		return number, nil
	}

	number, err := table.places.nextNumber()
	if err != nil {
		return 0, err
	}

	place, packs := table.pack(text)
	if packs {
		table.packed.add(number)
	} else {
		place = table.write(text)
	}

	table.places.add(place)
	table.index.add(table.hash(number), number, table.hash)

	return number, nil
}

func (table *textTable) hash(number uint32) uint64 {
	if table.packed.has(number) {
		return maphash.Comparable(table.seed, *table.places.at(int(number)))
	}

	return maphash.String(table.seed, table.text(number))
}

// learn selects the prefix one time. No earlier text can have the packed
// form, because the first such text selects the prefix.
func (table *textTable) learn(text []byte) {
	if table.learned || len(text) < packedDigits {
		return
	}

	start := len(text) - packedDigits
	if _, valid := parseDigits(text[start:]); valid {
		table.prefix = string(text[:start])
		table.learned = true
	}
}

func (table *textTable) pack(text []byte) (uint64, bool) {
	start := len(table.prefix)
	if !table.learned || len(text) != start+packedDigits || string(text[:start]) != table.prefix {
		return 0, false
	}

	return parseDigits(text[start:])
}

// parseDigits rejects uppercase digits. A packed text returns lowercase
// digits, and the bytes of a text must not change.
func parseDigits(text []byte) (uint64, bool) {
	value := uint64(0)

	for _, character := range text {
		value <<= digitBits

		switch {
		case character >= '0' && character <= '9':
			value |= uint64(character - '0')
		case character >= 'a' && character <= 'f':
			value |= uint64(character-'a') + firstLetter
		default:
			return 0, false
		}
	}

	return value, true
}

// write copies the text to a block and returns its place.
func (table *textTable) write(text []byte) uint64 {
	block := table.blockFor(len(text))
	place := (uint64(len(table.blocks))-1)<<(placeBits+placeBits) | uint64(len(text))
	// An empty text can follow a full block, and any offset is correct for it.
	place |= (uint64(len(block.String())) & placeMask) << placeBits

	block.Write(text)

	return place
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
