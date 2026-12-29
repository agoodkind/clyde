package reorienttag

import (
	"strconv"
	"strings"
)

func FramedTranscriptV2(segments []Segment) string {
	return joinedTranscript(segments, TranscriptFormatMarkerV2, EncodeSegmentV2)
}

// JoinedTranscript builds the version 3 transcript from separate strings. The
// equality test compares FramedTranscript with it.
func JoinedTranscript(segments []Segment) string {
	texts := make([]string, len(segments))
	for index, segment := range segments {
		texts[index] = segment.Text
	}

	boundary := SelectBoundary(texts)

	return joinedTranscript(
		segments,
		boundary.Header(),
		func(segment Segment) string {
			return segmentRolePrefix + strconv.Quote(string(segment.Role)) +
				segmentKindPrefix + strconv.Quote(string(segment.Kind)) + segmentHeaderEnd +
				segment.Text + boundary.footer()
		},
	)
}

func joinedTranscript(segments []Segment, header string, encode func(Segment) string) string {
	if len(segments) == 0 {
		return ""
	}

	frames := make([]string, len(segments))
	for index, segment := range segments {
		frames[index] = encode(segment)
	}

	return PreCompactionTranscriptOpen + "\n" + header + "\n" +
		strings.Join(frames, segmentSeparator) + "\n" + PreCompactionTranscriptClose
}
