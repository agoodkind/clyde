package cursorjsonl

import "testing"

// Cursor writes an empty query when the user attaches context without typing.
func TestUnwrapUserEnvelopeEmptyQueryBody(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "newline body",
			input: "<user_query>\n</user_query>",
			want:  "",
		},
		{
			name:  "newline body after an attachment",
			input: "<attached>notes.md</attached>\n<user_query>\n</user_query>",
			want:  "<attached>notes.md</attached>\n",
		},
		{
			name:  "blank line body",
			input: "<user_query>\n\n</user_query>",
			want:  "",
		},
		{
			name:  "no body at all",
			input: "<user_query></user_query>",
			want:  "",
		},
		{
			name:  "body of spaces",
			input: "<user_query>\n   </user_query>",
			want:  "",
		},
		{
			name:  "text survives after the envelope",
			input: "<user_query>\n</user_query>trailing",
			want:  "trailing",
		},
	}
	for _, testCase := range cases {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				t.Parallel()
				got, _ := UnwrapUserEnvelope(testCase.input)
				if got != testCase.want {
					t.Fatalf(
						"UnwrapUserEnvelope(%q) = %q, want %q",
						testCase.input,
						got,
						testCase.want,
					)
				}
			},
		)
	}
}

// TestUnwrapUserEnvelopeKeepsTypedQuery pins the ordinary case beside the empty
// one, so a fix for the inverted slice cannot quietly widen what it removes.
func TestUnwrapUserEnvelopeKeepsTypedQuery(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "one line",
			input: "<user_query>\nhello\n</user_query>",
			want:  "hello",
		},
		{
			name:  "only Cursor padding comes off the end",
			input: "<user_query>\n\n  hello\u00a0\v \t\f\r\n</user_query>",
			want:  "\n  hello\u00a0\v",
		},
		{
			name:  "duplicate closing marker",
			input: "<user_query>hello</user_query></user_query>",
			want:  "<user_query>hello</user_query></user_query>",
		},
		{
			name:  "duplicate opening marker",
			input: "<user_query><user_query>hello</user_query>",
			want:  "<user_query><user_query>hello</user_query>",
		},
		{
			name:  "indented paste keeps its shape",
			input: "<user_query>\n    indented\n</user_query>",
			want:  "    indented",
		},
		{
			name:  "attachment before the query",
			input: "<attached>a.go</attached>\n<user_query>\nwhy\n</user_query>",
			want:  "<attached>a.go</attached>\nwhy",
		},
	}
	for _, testCase := range cases {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				t.Parallel()
				got, _ := UnwrapUserEnvelope(testCase.input)
				if got != testCase.want {
					t.Fatalf(
						"UnwrapUserEnvelope(%q) = %q, want %q",
						testCase.input,
						got,
						testCase.want,
					)
				}
			},
		)
	}
}
