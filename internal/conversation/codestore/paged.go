package codestore

import (
	"errors"
	"math"

	"goodkind.io/clyde/internal/conversation/staticembed"
)

// pageItems is the number of values in one page.
const pageItems = 65536

var errTooManyValues = errors.New("the collection has more values than a number can identify")

// paged is a list in pages of equal size. A slice copies all values when it
// grows, and it reserves about a quarter more memory. A new page does neither.
type paged[T row | staticembed.Code | uint8 | uint16 | uint32 | uint64 | int64] struct {
	pages  [][]T
	length int
}

func (list *paged[T]) at(index int) *T {
	return &list.pages[index/pageItems][index%pageItems]
}

// nextNumber returns the index of the value that add saves next.
func (list *paged[T]) nextNumber() (uint32, error) {
	if list.length < 0 || list.length >= math.MaxUint32 {
		return 0, errTooManyValues
	}

	return uint32(list.length), nil
}

func (list *paged[T]) add(value T) {
	if list.length == len(list.pages)*pageItems {
		list.pages = append(list.pages, make([]T, pageItems))
	}

	*list.at(list.length) = value
	list.length++
}

// truncate removes the values at the end and keeps their pages.
func (list *paged[T]) truncate(length int) {
	list.length = length
}
