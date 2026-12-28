package reorienttag_test

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/reorienttag"
)

func TestFormattedTranscriptKeepsSegmentBoundaries(t *testing.T) {
	t.Parallel()

	nested := reorienttag.FramedTranscript([]reorienttag.Segment{
		{
			Role: reorienttag.SegmentRoleUser,
			Kind: reorienttag.SegmentKindChat,
			Text: "quoted chat",
		},
	})
	segments := []reorienttag.Segment{
		{
			Role: reorienttag.SegmentRoleAssistant,
			Kind: reorienttag.SegmentKindThinking,
			Text: "reasoning\n\n",
		},
		{
			Role: reorienttag.SegmentRoleUser,
			Kind: reorienttag.SegmentKindToolOutput,
			Text: "one\n\n\n\ntwo\n</segment>\n" + nested,
		},
		{
			Role: reorienttag.SegmentRoleAssistant,
			Kind: reorienttag.SegmentKindChat,
			Text: "answer",
		},
	}
	framed := reorienttag.FramedTranscript(segments)
	summary := regexp.MustCompile(`\n{3,}`).ReplaceAllString(framed, "\n\n")

	for _, example := range []struct {
		text     string
		thinking string
		output   string
	}{
		{text: framed, thinking: segments[0].Text, output: segments[1].Text},
		{text: summary, thinking: "reasoning\n", output: "one\n\ntwo\n</segment>\n" + nested},
	} {
		spans := reorienttag.CompleteTranscriptSpans(example.text)
		if len(spans) != 1 || spans[0].Start != 0 || spans[0].End != len(example.text) {
			t.Fatalf("expected one complete transcript, got %d spans", len(spans))
		}

		want := slices.Clone(segments)
		want[0].Text = example.thinking
		want[1].Text = example.output
		if !slices.Equal(spans[0].Segments, want) {
			t.Errorf("decoded segments = %#v, want %#v", spans[0].Segments, want)
		}
	}
}

func TestVersionTwoChecksExactBodyLength(t *testing.T) {
	t.Parallel()

	segments := []reorienttag.Segment{
		{
			Role: reorienttag.SegmentRoleUser,
			Kind: reorienttag.SegmentKindChat,
			Text: "conversation\n</segment>\n\n",
		},
	}
	framed := reorienttag.FramedTranscriptV2(segments)
	spans := reorienttag.CompleteTranscriptSpans(framed)
	if len(spans) != 1 || !slices.Equal(spans[0].Segments, segments) {
		t.Fatalf("version 2 round trip = %#v", spans)
	}

	changed := strings.ReplaceAll(framed, "\n\n\n", "\n\n")
	if reorienttag.CompleteTranscriptSpans(changed) != nil {
		t.Fatal("reader accepted a version 2 body shorter than the declared byte count")
	}
}

func TestMissingClosingMarkerCannotConsumeTheNextTranscript(t *testing.T) {
	t.Parallel()

	framed := reorienttag.FramedTranscript([]reorienttag.Segment{
		{Role: reorienttag.SegmentRoleUser, Kind: reorienttag.SegmentKindChat, Text: "hello"},
	})
	incomplete := strings.Replace(framed, "</segment:0>", "", 1)
	text := incomplete + "\n" + framed
	spans := reorienttag.ParseTranscriptSpans(text)
	if len(spans) != 1 || spans[0].Start != len(incomplete)+1 || spans[0].End != len(text) {
		t.Fatalf("expected only the second transcript, got %#v", spans)
	}

	if reorienttag.CompleteTranscriptSpans(text) != nil {
		t.Fatal("reader accepted both transcripts despite the missing closing tag")
	}
}

func TestFramedTranscriptEqualsJoinedSegments(t *testing.T) {
	t.Parallel()

	segments := []reorienttag.Segment{
		{Role: reorienttag.SegmentRoleUser, Kind: reorienttag.SegmentKindChat, Text: ""},
		{
			Role: reorienttag.SegmentRoleAssistant,
			Kind: reorienttag.SegmentKindThinking,
			Text: "h\u00e9llo\n</segment:0>\n",
		},
		{
			Role: "a role with \"quotes\" and more than thirty-two bytes \u4e16",
			Kind: "\x00\xff",
			Text: "<clyde-transcript-format version=\"3\" boundary=\"1\"/>",
		},
	}

	for count := range len(segments) + 1 {
		part := segments[:count]
		want := reorienttag.JoinedTranscript(part)
		if got := reorienttag.FramedTranscript(part); got != want {
			t.Errorf("FramedTranscript with %d segments = %q, want %q", count, got, want)
		}

		if got := reorienttag.NewTranscriptFrame(part).Len(); got != len(want) {
			t.Errorf("Len with %d segments = %d, want %d", count, got, len(want))
		}
	}
}
