package codestore

const wordBits = 64

// bitSet is a set of numbers that uses one bit for each number up to the
// largest one.
type bitSet []uint64

func (set *bitSet) add(number uint32) {
	word := int(number / wordBits)
	for len(*set) <= word {
		*set = append(*set, 0)
	}

	(*set)[word] |= 1 << (number % wordBits)
}

func (set *bitSet) has(number uint32) bool {
	word := int(number / wordBits)

	return word < len(*set) && (*set)[word]&(1<<(number%wordBits)) != 0
}
