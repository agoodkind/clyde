package cursorstore

import (
	"crypto/sha256"
	"hash"
	"strconv"
)

const (
	decimalBase = 10
	// maxDecimalIntegerBytes is the length of the longest decimal int64.
	maxDecimalIntegerBytes = 20
)

// fingerprintHasher computes a SHA-256 digest over length-prefixed fields. The
// length prefix keeps two different field lists from producing equal input.
// One goroutine at a time can use a hasher.
type fingerprintHasher struct {
	digest hash.Hash
	// scratch stores one encoded field and keeps its capacity for the next.
	scratch []byte
}

func newFingerprintHasher() *fingerprintHasher {
	return &fingerprintHasher{digest: sha256.New(), scratch: nil}
}

func (hasher *fingerprintHasher) writeString(field string) {
	hasher.startField(len(field))
	hasher.scratch = append(hasher.scratch, field...)
	_, _ = hasher.digest.Write(hasher.scratch)
}

func (hasher *fingerprintHasher) writeBytes(field []byte) {
	hasher.startField(len(field))
	hasher.scratch = append(hasher.scratch, field...)
	_, _ = hasher.digest.Write(hasher.scratch)
}

// writeInteger writes the decimal text of value as one field.
func (hasher *fingerprintHasher) writeInteger(value int64) {
	var digits [maxDecimalIntegerBytes]byte
	hasher.writeBytes(strconv.AppendInt(digits[:0], value, decimalBase))
}

// writeRaw adds bytes without a length prefix.
func (hasher *fingerprintHasher) writeRaw(data []byte) {
	_, _ = hasher.digest.Write(data)
}

func (hasher *fingerprintHasher) startField(length int) {
	hasher.scratch = strconv.AppendInt(hasher.scratch[:0], int64(length), decimalBase)
	hasher.scratch = append(hasher.scratch, ':')
}

// sum returns the digest of every field written so far.
func (hasher *fingerprintHasher) sum() [sha256.Size]byte {
	var digest [sha256.Size]byte
	hasher.digest.Sum(digest[:0])

	return digest
}
