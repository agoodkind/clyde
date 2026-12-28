package codestore

const (
	smallestIndex = 16
	// indexGrowth keeps the number of slots a power of two.
	indexGrowth = 2
	// fullIndexParts and allIndexParts limit an index to three quarters of its
	// slots. The empty slots keep each search short.
	fullIndexParts = 3
	allIndexParts  = 4
)

// slotIndex finds a number by the hash of its value. It stores only the
// numbers, and the caller stores the values. The garbage collector does not
// scan it.
type slotIndex struct {
	// slots has the number plus one, and zero marks an empty slot.
	slots []uint32
	used  int
}

func (index *slotIndex) find(hash uint64, equal func(number uint32) bool) (uint32, bool) {
	if len(index.slots) == 0 {
		return 0, false
	}

	mask := uint64(len(index.slots)) - 1
	for slot := hash & mask; index.slots[slot] != 0; slot = (slot + 1) & mask {
		if number := index.slots[slot] - 1; equal(number) {
			return number, true
		}
	}

	return 0, false
}

// add saves a number that find did not return. hashOf returns the hash of an
// earlier number, because a larger index has other slots.
func (index *slotIndex) add(hash uint64, number uint32, hashOf func(number uint32) uint64) {
	if (index.used+1)*allIndexParts > len(index.slots)*fullIndexParts {
		previous := index.slots
		index.slots = make([]uint32, max(len(previous)*indexGrowth, smallestIndex))

		for _, saved := range previous {
			if saved != 0 {
				index.place(hashOf(saved-1), saved)
			}
		}
	}

	index.place(hash, number+1)
	index.used++
}

func (index *slotIndex) place(hash uint64, saved uint32) {
	mask := uint64(len(index.slots)) - 1

	slot := hash & mask
	for index.slots[slot] != 0 {
		slot = (slot + 1) & mask
	}

	index.slots[slot] = saved
}
