package reorienttag

import (
	"strconv"
	"strings"
)

// EncodeSegmentV2 recreates one historical byte-counted segment.
//
// Historical request replay needs the original UTF-8 byte count even
// when the stored summary contains fewer newlines.
//
//	<segment role="user" kind="chat" bytes="2">
//	hi
//	</segment>
func EncodeSegmentV2(segment Segment) string {
	var builder strings.Builder
	builder.WriteString(segmentRolePrefix)
	builder.WriteString(strconv.Quote(string(segment.Role)))
	builder.WriteString(segmentKindPrefix)
	builder.WriteString(strconv.Quote(string(segment.Kind)))
	builder.WriteString(segmentBytesPrefix)
	builder.WriteString(strconv.Quote(strconv.Itoa(len(segment.Text))))
	builder.WriteString(segmentHeaderEnd)
	builder.WriteString(segment.Text)
	builder.WriteString(segmentFooter)

	return builder.String()
}

// FramedTranscriptV2 recreates a byte-counted transcript.
//
// Use the complete wrapper to compare a replayed request with a saved
// version 2 summary.
//
//	original := FramedTranscriptV2(segments)
func FramedTranscriptV2(segments []Segment) string {
	return wrapTranscript(encodeTranscript(segments, TranscriptFormatMarkerV2, EncodeSegmentV2))
}

func readByteCountedText(text string, position int) (string, int, bool) {
	length, position, valid := readByteCount(text, position)
	if !valid || length > len(text)-position {
		return "", 0, false
	}

	body := text[position : position+length]
	position, valid = consumeLiteral(text, position+length, segmentFooter)
	if !valid {
		return "", 0, false
	}

	return body, position, true
}

// ParseSegmentHeaderV2 reads a historical segment header.
//
// Replay uses the declared body size to test a cut in the first retained
// segment. The input starts at the segment's opening tag.
//
//	role, kind, size, valid := ParseSegmentHeaderV2(text)
func ParseSegmentHeaderV2(text string) (SegmentRole, SegmentKind, int, bool) {
	role, kind, position, valid := readSegmentAttributes(text, 0)
	if !valid {
		return "", "", 0, false
	}

	length, _, valid := readByteCount(text, position)

	return role, kind, length, valid
}

func readByteCount(text string, position int) (int, int, bool) {
	position, valid := consumeLiteral(text, position, segmentBytesPrefix)
	if !valid {
		return 0, 0, false
	}

	length, position, valid := consumeLength(text, position)
	if !valid {
		return 0, 0, false
	}

	next, valid := consumeLiteral(text, position, segmentHeaderEnd)

	return length, next, valid
}
