package capture

import "iter"

const (
	// smallestPiece keeps the number of pieces of one body low.
	smallestPiece = 2 * 1024
	// largestPiece limits a piece without a place to split.
	largestPiece = 32 * 1024
	// splitWindow is the number of bytes that decide about one place. Each step
	// shifts the 64-bit state by one bit, and older bytes have left it.
	splitWindow = 64
	// splitMask selects about one place in 2,048 bytes. It has the 11 highest bits,
	// because only they depend on the whole window.
	splitMask = uint64(0xffe0000000000000)
)

// splitValues has one mixed number for each byte value. The constants are from
// the SplitMix64 generator. A change of them makes equal text in the open file
// split at other places once.
var splitValues = func() [256]uint64 {
	const (
		step        = 0x9e3779b97f4a7c15
		firstMix    = 0xbf58476d1ce4e5b9
		secondMix   = 0x94d049bb133111eb
		firstShift  = 30
		secondShift = 27
		thirdShift  = 31
	)

	var values [256]uint64

	state := uint64(0)

	for index := range values {
		state += step
		mixed := (state ^ state>>firstShift) * firstMix
		mixed = (mixed ^ mixed>>secondShift) * secondMix
		values[index] = mixed ^ mixed>>thirdShift
	}

	return values
}()

// bodyPieces splits a body at places that depend only on nearby bytes.
//
// Two bodies with equal text then have equal pieces, although the text starts
// at a different position.
//
//   - A body of 1,000 bytes is one piece.
//   - A new message at the start changes only the first pieces.
func bodyPieces(body []byte) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		for len(body) > 0 {
			length := pieceLength(body)
			if !yield(body[:length:length]) {
				return
			}

			body = body[length:]
		}
	}
}

func pieceLength(body []byte) int {
	if len(body) <= smallestPiece {
		return len(body)
	}

	end := min(len(body), largestPiece)

	var state uint64

	for index := smallestPiece - splitWindow; index < end; index++ {
		state = state<<1 + splitValues[body[index]]
		if index >= smallestPiece && state&splitMask == 0 {
			return index + 1
		}
	}

	return end
}
