package util

import "testing"

func TestCountLines(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
		want int
	}{
		{name: "trailing newline", body: "a\nb\nc\n", want: 3},
		{name: "no trailing newline", body: "a\nb\nc", want: 3},
		{name: "empty", body: "", want: 0},
	}
	for _, tc := range cases {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				if got := CountLines([]byte(tc.body)); got != tc.want {
					t.Errorf("CountLines() = %d, want %d", got, tc.want)
				}
			},
		)
	}
}
