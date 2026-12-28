package codestore

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// packedForms returns texts near the packed form of the prefix "item-".
func packedForms(source *rand.Rand) []string {
	digits := fmt.Sprintf("%016x", source.Uint64())
	position := source.IntN(packedDigits)

	return []string{
		"item-" + digits,
		"item-" + strings.ToUpper(digits),
		"item-" + digits[:position] + "A" + digits[position+1:],
		"item-" + digits[:position] + "g" + digits[position+1:],
		"item-" + digits[:position] + ":" + digits[position+1:],
		"item-" + digits[1:],
		"item-" + digits + "0",
		"item-" + digits[:position],
		"iten-" + digits,
		"Item-" + digits,
		"item" + digits,
		"item-item-" + digits,
		digits,
		strings.Repeat("0", packedDigits),
		"item-" + strings.Repeat("0", packedDigits),
		"item-" + strings.Repeat("f", packedDigits),
		"item-",
		"\xff\x00" + digits,
		"",
	}
}

// TestTextTableMatchesTexts interns packed, unpacked, and mixed texts after
// different first texts. It compares the numbers, texts, searches, and order
// with the strings.
func TestTextTableMatchesTexts(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		first  []string
		prefix string
		packs  bool
	}{
		"the prefix comes from the first text": {
			first:  []string{"item-0123456789abcdef"},
			prefix: "item-",
			packs:  true,
		},
		"other texts come first": {
			first:  []string{"", "a", "item-0123456789ABCDEF", "item-0123456789abcdef"},
			prefix: "item-",
			packs:  true,
		},
		"the prefix is empty": {
			first:  []string{"0123456789abcdef"},
			prefix: "",
			packs:  true,
		},
		"the first text is longer": {
			first:  []string{"item-0123456789abcdef0"},
			prefix: "item-0",
			packs:  true,
		},
		"the prefix is longer than the stack buffer": {
			first:  []string{strings.Repeat("p", 2*textStackSize) + "0123456789abcdef"},
			prefix: strings.Repeat("p", 2*textStackSize),
			packs:  true,
		},
	}
	for name, testCase := range cases {
		t.Run(
			name,
			func(t *testing.T) {
				t.Parallel()

				source := rand.New(rand.NewPCG(7, 8))
				table := newTextTable()
				numbers := map[string]uint32{}
				texts := slices.Clone(testCase.first)

				for range 400 {
					texts = append(texts, packedForms(source)...)
					texts = append(texts, fmt.Sprintf("%s%016x", testCase.prefix, source.Uint64()))
				}

				for _, text := range texts {
					want, known := numbers[text]
					if !known {
						want = uint32(len(numbers))
					}

					if _, found := table.find([]byte(text)); found != known {
						t.Fatalf("find(%q) before intern = %v, want %v", text, found, known)
					}

					if got, err := table.intern([]byte(text)); err != nil || got != want {
						t.Fatalf("intern(%q) = %d, %v; want %d", text, got, err, want)
					}

					numbers[text] = want
				}

				packed := 0

				for text, number := range numbers {
					if got := table.text(number); got != text {
						t.Fatalf("text(%d) = %q, want %q", number, got, text)
					}

					if got, found := table.find([]byte(text)); !found || got != number {
						t.Fatalf("find(%q) = %d, %v; want %d", text, got, found, number)
					}

					digits, hasPrefix := strings.CutPrefix(text, testCase.prefix)
					want := hasPrefix && len(digits) == packedDigits &&
						strings.Trim(digits, "0123456789abcdef") == ""

					if table.packed.has(number) != want {
						t.Fatalf("the table packs %q: %v, want %v", text, !want, want)
					}

					if want {
						packed++
					}
				}

				if (packed > 1) != testCase.packs || packed == len(numbers) {
					t.Fatalf("the table packs %d of %d texts", packed, len(numbers))
				}

				for range 200_000 {
					left, right := texts[source.IntN(len(texts))], texts[source.IntN(len(texts))]
					want := strings.Compare(left, right)

					if got := table.compare(numbers[left], numbers[right]); got != want {
						t.Fatalf("compare(%q, %q) = %d, want %d", left, right, got, want)
					}
				}
			},
		)
	}
}

func TestTextTableComparesWithoutAllocations(t *testing.T) {
	table := newTextTable()

	for _, text := range []string{"item-0123456789abcdef", "item-0123456789abcdee", "item-x"} {
		if _, err := table.intern([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}

	allocations := testing.AllocsPerRun(
		100,
		func() {
			if table.compare(0, 1) != 1 || table.compare(0, 2) != -1 || table.compare(2, 0) != 1 {
				t.Error("the order of the texts is not correct")
			}
		},
	)
	if allocations != 0 {
		t.Errorf("compare allocates %.0f objects, want 0", allocations)
	}
}
