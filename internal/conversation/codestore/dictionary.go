package codestore

import (
	"errors"
	"hash/maphash"
	"math"

	"goodkind.io/lm-semantic-search/collection"
)

var errTooManyColumnValues = errors.New("column has more distinct values than a cell ID can name")

// dictionary stores each different value of a column once and identifies it by
// an ID. ID 0 represents an absent value. The first null value reserves
// nullID. The list of the column type also has an unused item for each of
// these two IDs.
type dictionary struct {
	columnType collection.ScalarType
	integers   paged[int64]
	booleans   []bool
	texts      []string
	count      uint32
	// nullID is zero before the column has a null value.
	nullID uint32
	seed   maphash.Seed
	index  slotIndex
}

func newDictionary(columnType collection.ScalarType) *dictionary {
	values := &dictionary{
		columnType: columnType,
		integers:   paged[int64]{pages: nil, length: 0},
		booleans:   nil,
		texts:      nil,
		count:      0,
		nullID:     0,
		seed:       maphash.MakeSeed(),
		index:      slotIndex{slots: nil, used: 0},
	}
	values.add(collection.EmptyScalar())

	return values
}

// value returns the value of an ID. Only the field of the column type can
// differ from zero.
func (values *dictionary) value(number uint32) collection.ScalarValue {
	value := collection.EmptyScalar()
	if number == 0 {
		return value
	}

	value.Type = values.columnType
	if number == values.nullID {
		value.Null = true

		return value
	}

	switch values.columnType {
	case collection.ScalarTypeInt64:
		value.Int64 = *values.integers.at(int(number))
	case collection.ScalarTypeBool:
		value.Bool = values.booleans[number]
	case collection.ScalarTypeString:
		value.String = values.texts[number]
	}

	return value
}

func (values *dictionary) present(id uint32) bool {
	return id != 0 && id != values.nullID
}

// selectTexts returns the IDs of the present values with a wanted text. A value
// of a column with another type has an empty text.
func (values *dictionary) selectTexts(texts []string) *bitSet {
	selected := new(bitSet)

	wanted := make(map[string]struct{}, len(texts))
	for _, text := range texts {
		wanted[text] = struct{}{}
	}

	if len(wanted) == 0 {
		return selected
	}

	for id := range values.count {
		if _, found := wanted[values.value(id).String]; found && values.present(id) {
			selected.add(id)
		}
	}

	return selected
}

// intern returns the ID of a value. The row log stores only the field of the
// column type, and intern ignores the other fields.
func (values *dictionary) intern(value collection.ScalarValue) (uint32, error) {
	if value.Null {
		return values.internNull(value)
	}

	hash := values.hash(value)
	if id, found := values.index.find(
		hash,
		func(number uint32) bool { return values.equal(number, value) },
	); found {
		return id, nil
	}

	next, err := values.nextID()
	if err != nil {
		return 0, err
	}

	values.add(value)
	values.index.add(
		hash,
		next,
		func(saved uint32) uint64 { return values.hash(values.value(saved)) },
	)

	return next, nil
}

func (values *dictionary) internNull(value collection.ScalarValue) (uint32, error) {
	if values.nullID != 0 {
		return values.nullID, nil
	}

	next, err := values.nextID()
	if err != nil {
		return 0, err
	}

	values.add(value)
	values.nullID = next

	return next, nil
}

func (values *dictionary) nextID() (uint32, error) {
	if values.count == math.MaxUint32 {
		return 0, errTooManyColumnValues
	}

	return values.count, nil
}

func (values *dictionary) add(value collection.ScalarValue) {
	switch values.columnType {
	case collection.ScalarTypeInt64:
		values.integers.add(value.Int64)
	case collection.ScalarTypeBool:
		values.booleans = append(values.booleans, value.Bool)
	case collection.ScalarTypeString:
		values.texts = append(values.texts, value.String)
	}

	values.count++
}

func (values *dictionary) hash(value collection.ScalarValue) uint64 {
	switch values.columnType {
	case collection.ScalarTypeInt64:
		return maphash.Comparable(values.seed, value.Int64)
	case collection.ScalarTypeBool:
		return maphash.Comparable(values.seed, value.Bool)
	case collection.ScalarTypeString:
	}

	return maphash.String(values.seed, value.String)
}

func (values *dictionary) equal(number uint32, value collection.ScalarValue) bool {
	switch values.columnType {
	case collection.ScalarTypeInt64:
		return *values.integers.at(int(number)) == value.Int64
	case collection.ScalarTypeBool:
		return values.booleans[number] == value.Bool
	case collection.ScalarTypeString:
	}

	return values.texts[number] == value.String
}

// decisions returns the result of decide for each ID. It changes one field of
// one value, because a call of value for each ID more than doubles the time.
func (values *dictionary) decisions(
	decide func(value collection.ScalarValue, present bool) truth,
) []truth {
	results := make([]truth, values.count)
	value := collection.EmptyScalar()
	results[0] = decide(value, false)

	value.Type = values.columnType
	for number := uint32(1); number < values.count; number++ {
		switch values.columnType {
		case collection.ScalarTypeInt64:
			value.Int64 = *values.integers.at(int(number))
		case collection.ScalarTypeBool:
			value.Bool = values.booleans[number]
		case collection.ScalarTypeString:
			value.String = values.texts[number]
		}

		results[number] = decide(value, true)
	}

	if values.nullID != 0 {
		results[values.nullID] = decide(values.value(values.nullID), false)
	}

	return results
}
