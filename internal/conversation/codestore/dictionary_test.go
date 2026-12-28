package codestore

import (
	"math"
	"math/rand/v2"
	"strconv"
	"testing"

	"goodkind.io/lm-semantic-search/collection"
)

func nullScalar(columnType collection.ScalarType) collection.ScalarValue {
	return collection.ScalarValue{Type: columnType, Null: true, String: "", Bool: false, Int64: 0}
}

// TestDictionaryMatchesOrderedValues compares each ID with the position of the
// value in a list of different values in their first order.
func TestDictionaryMatchesOrderedValues(t *testing.T) {
	t.Parallel()

	source := rand.New(rand.NewPCG(5, 6))
	cases := map[collection.ScalarType]func() collection.ScalarValue{
		collection.ScalarTypeInt64: func() collection.ScalarValue {
			choices := []int64{math.MinInt64, math.MaxInt64, 0, source.Int64N(3 * pageItems)}

			return collection.Int64Scalar(choices[source.IntN(len(choices))])
		},
		collection.ScalarTypeBool: func() collection.ScalarValue {
			return collection.BoolScalar(source.IntN(2) == 0)
		},
		collection.ScalarTypeString: func() collection.ScalarValue {
			choices := []string{"", strconv.Itoa(source.IntN(5000))}

			return collection.StringScalar(choices[source.IntN(len(choices))])
		},
	}

	for columnType, next := range cases {
		values := newDictionary(columnType)
		ordered := []collection.ScalarValue{collection.EmptyScalar()}
		ids := map[collection.ScalarValue]uint32{}

		for step := range 6 * pageItems {
			value := next()
			if step%9 == 5 {
				value = nullScalar(columnType)
			}

			want, known := ids[value]
			if !known {
				want = uint32(len(ordered))
				ids[value] = want
				ordered = append(ordered, value)
			}

			if got, err := values.intern(value); err != nil || got != want {
				t.Fatalf("intern(%+v) = %d, %v; want %d", value, got, err, want)
			}
		}

		if int(values.count) != len(ordered) {
			t.Fatalf("%s dictionary has %d IDs, want %d", columnType, values.count, len(ordered))
		}

		last := ordered[len(ordered)-1]
		decide := func(value collection.ScalarValue, present bool) truth {
			switch {
			case !present:
				return truthUnknown
			case value == last:
				return truthTrue
			default:
				return truthFalse
			}
		}
		decisions := values.decisions(decide)

		for id, want := range ordered {
			number := uint32(id)
			if got := decide(want, id != 0 && !want.Null); decisions[id] != got {
				t.Fatalf("%s decision %d = %d, want %d", columnType, id, decisions[id], got)
			}

			if got := values.value(number); got != want {
				t.Fatalf("%s value %d = %+v, want %+v", columnType, id, got, want)
			}

			if got := values.present(number); got != (id != 0 && !want.Null) {
				t.Fatalf("%s present(%d) = %v", columnType, id, got)
			}
		}
	}
}
