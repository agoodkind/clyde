package cursorstore

import (
	"crypto/sha256"
	"hash"
	"math"
	"strconv"
	"strings"
	"testing"
)

// writeReferenceField is the field encoding that stored Clyde stamps depend on.
func writeReferenceField(hasher hash.Hash, field string) {
	_, _ = hasher.Write([]byte(strconv.Itoa(len(field))))
	_, _ = hasher.Write([]byte{':'})
	_, _ = hasher.Write([]byte(field))
}

func TestFingerprintHasherKeepsTheReferenceDigest(t *testing.T) {
	t.Parallel()

	reference := sha256.New()
	hasher := newFingerprintHasher()

	assertEqual := func(field string) {
		t.Helper()

		if got := hasher.sum(); string(got[:]) != string(reference.Sum(nil)) {
			t.Fatalf("digest after %s differs from the reference digest", field)
		}
	}

	for _, field := range []string{
		"",
		"a",
		"12:3",
		"é漢\x00",
		strings.Repeat("x", 70_000),
		"short",
	} {
		writeReferenceField(reference, field)
		hasher.writeString(field)
		assertEqual("a string")

		writeReferenceField(reference, field)
		hasher.writeBytes([]byte(field))
		assertEqual("bytes")
	}

	for _, value := range []int64{0, -1, 42, math.MaxInt64, math.MinInt64} {
		writeReferenceField(reference, strconv.FormatInt(value, 10))
		hasher.writeInteger(value)
		assertEqual("an integer")
	}

	_, _ = reference.Write([]byte("raw"))
	hasher.writeRaw([]byte("raw"))
	assertEqual("raw bytes")
}

func TestFingerprintOfKeepsTheReferenceDigest(t *testing.T) {
	t.Parallel()

	var bubble Bubble
	bubble.Type = 2
	bubble.Text = "answer"
	bubble.Thinking.Text = "reason"

	var call BubbleToolCall
	call.ToolCallID = "call-1"
	call.Name = "read_file"
	call.RawArgs = `{"path":"a"}`
	call.Result = BubbleToolResult(`{"ok":true}`)
	call.Status = "completed"
	bubble.ToolCall = &call

	reference := sha256.New()

	for _, field := range []string{
		"2",
		bubble.Text,
		bubble.Thinking.Text,
		call.ToolCallID,
		call.Name,
		call.RawArgs,
		string(call.Result),
		call.Status,
	} {
		writeReferenceField(reference, field)
	}

	if got := fingerprintOf(bubble); string(got[:]) != string(reference.Sum(nil)) {
		t.Fatal("fingerprintOf differs from the reference digest")
	}
}
