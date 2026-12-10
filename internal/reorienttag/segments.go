package reorienttag

import (
	"strconv"
	"strings"
)

// TranscriptFormatMarkerV2 identifies historical byte-counted transcripts.
const TranscriptFormatMarkerV2 = `<clyde-transcript-format version="2"/>`

// SegmentKind identifies the content kind of a framed segment.
type SegmentKind string

const (
	// SegmentKindChat identifies user or assistant text.
	SegmentKindChat SegmentKind = "chat"
	// SegmentKindThinking identifies model reasoning text.
	SegmentKindThinking SegmentKind = "thinking"
	// SegmentKindToolCall identifies tool call input.
	SegmentKindToolCall SegmentKind = "tool_call"
	// SegmentKindToolOutput identifies tool call result text.
	SegmentKindToolOutput SegmentKind = "tool_output"
	// SegmentKindSystem identifies text from a system role message, including
	// hook context sent as a system message.
	SegmentKindSystem SegmentKind = "system"
	// SegmentKindOther identifies a block kind or role that the injector does
	// not classify.
	SegmentKindOther SegmentKind = "other"
)

// SegmentRole identifies the wire role of the message containing a framed
// segment.
type SegmentRole string

const (
	// SegmentRoleUser identifies a user message.
	SegmentRoleUser SegmentRole = "user"
	// SegmentRoleAssistant identifies an assistant message.
	SegmentRoleAssistant SegmentRole = "assistant"
	// SegmentRoleSystem identifies a system message.
	SegmentRoleSystem SegmentRole = "system"
	// SegmentRoleOther identifies a role that the injector does not name.
	SegmentRoleOther SegmentRole = "other"
)

// Segment stores a retained content block with its role, kind, and exact text.
type Segment struct {
	Role SegmentRole
	Kind SegmentKind
	Text string
}

// TranscriptSpan stores a framed transcript and its decoded segments in order.
// Start is the byte offset of the open tag, and End is the byte offset after
// the close tag.
type TranscriptSpan struct {
	Start    int
	End      int
	Segments []Segment
}

const (
	segmentRolePrefix  = "<segment role="
	segmentKindPrefix  = " kind="
	segmentBytesPrefix = " bytes="
	segmentHeaderEnd   = ">\n"
	segmentFooter      = "\n</segment>"
	segmentSeparator   = "\n\n"
)

// ParseTranscriptSpans returns complete version 2 and version 3 transcripts.
//
// The spans record byte offsets in the input. A malformed wrapper can still
// contain a valid quoted transcript.
//
//	for _, span := range ParseTranscriptSpans(text) {
//	    original := text[span.Start:span.End]
//	    // ...
//	}
func ParseTranscriptSpans(text string) []TranscriptSpan {
	header := PreCompactionTranscriptOpen + "\n"
	var spans []TranscriptSpan
	var markers boundaryIndex

	position := 0
	for position < len(text) {
		offset := strings.Index(text[position:], header)
		if offset < 0 {
			break
		}

		start := position + offset
		segments, end, ok := parseTranscript(text, start+len(header), &markers)
		if !ok {
			position = start + len(header)

			continue
		}

		spans = append(spans, TranscriptSpan{Start: start, End: end, Segments: segments})
		position = end
	}

	return spans
}

// RemoveTranscriptSpans removes each fully parsed transcript from the text.
//
// The second result reports whether the input contained a complete span.
//
//	prose, removed := RemoveTranscriptSpans(summary)
//	if removed {
//		fmt.Println(prose)
//	}
func RemoveTranscriptSpans(text string) (string, bool) {
	spans := ParseTranscriptSpans(text)
	if len(spans) == 0 {
		return text, false
	}

	return textOutsideSpans(text, spans), true
}

// CompleteTranscriptSpans parses all recognized transcript wrappers in text.
//
// It returns nil when any wrapper start remains outside the parsed spans.
// An unframed wrapper can contain a quotation of a complete framed one.
//
//	spans := CompleteTranscriptSpans(summary)
//	fmt.Println(len(spans))
func CompleteTranscriptSpans(text string) []TranscriptSpan {
	spans := ParseTranscriptSpans(text)
	if ContainsTranscriptWrapper(textOutsideSpans(text, spans)) {
		return nil
	}

	return spans
}

func textOutsideSpans(text string, spans []TranscriptSpan) string {
	var builder strings.Builder
	previousEnd := 0

	for _, span := range spans {
		builder.WriteString(text[previousEnd:span.Start])
		previousEnd = span.End
	}

	builder.WriteString(text[previousEnd:])

	return builder.String()
}

// ContainsTranscriptWrapper recognizes framed and unframed wrapper starts.
//
// The opening tag must precede a format marker or an unframed role heading.
//
//	<pre-compaction-transcript>
//	### User
func ContainsTranscriptWrapper(text string) bool {
	if strings.Contains(text, PreCompactionTranscriptOpen+"\n"+TranscriptFormatMarkerV2+"\n") ||
		strings.Contains(text, PreCompactionTranscriptOpen+"\n"+formatV3Prefix) {
		return true
	}

	for _, heading := range [...]string{"User", "Assistant", "System", "Other"} {
		if strings.Contains(text, PreCompactionTranscriptOpen+"\n### "+heading+"\n\n") {
			return true
		}
	}

	return false
}

func parseTranscript(text string, position int, markers *boundaryIndex) ([]Segment, int, bool) {
	if next, ok := consumeLiteral(text, position, TranscriptFormatMarkerV2+"\n"); ok {
		return parseFramedBody(text, next, readByteCountedText)
	}

	boundary, next, ok := parseBoundary(text, position)
	if !ok {
		return nil, 0, false
	}

	if *markers == nil {
		*markers = indexBoundaries(text)
	}

	return parseFramedBody(text, next, (*markers)[boundary].readText)
}

type segmentTextReader func(string, int) (string, int, bool)

func parseFramedBody(text string, position int, readText segmentTextReader) ([]Segment, int, bool) {
	closing := "\n" + PreCompactionTranscriptClose
	var segments []Segment

	for {
		segment, next, ok := parseSegment(text, position, readText)
		if !ok {
			return nil, 0, false
		}

		segments = append(segments, segment)
		position = next
		if strings.HasPrefix(text[position:], closing) {
			return segments, position + len(closing), true
		}

		if !strings.HasPrefix(text[position:], segmentSeparator) {
			return nil, 0, false
		}

		position += len(segmentSeparator)
	}
}

func parseSegment(text string, position int, readText segmentTextReader) (Segment, int, bool) {
	noSegment := Segment{Role: "", Kind: "", Text: ""}
	role, kind, position, valid := readSegmentAttributes(text, position)
	if !valid {
		return noSegment, 0, false
	}

	body, next, valid := readText(text, position)
	if !valid {
		return noSegment, 0, false
	}

	return Segment{Role: role, Kind: kind, Text: body}, next, true
}

func readSegmentAttributes(text string, position int) (SegmentRole, SegmentKind, int, bool) {
	position, valid := consumeLiteral(text, position, segmentRolePrefix)
	if !valid {
		return "", "", 0, false
	}

	role, position, valid := consumeQuoted(text, position)
	if !valid || !knownRole(SegmentRole(role)) {
		return "", "", 0, false
	}

	position, valid = consumeLiteral(text, position, segmentKindPrefix)
	if !valid {
		return "", "", 0, false
	}

	kind, position, valid := consumeQuoted(text, position)
	if !valid || !knownKind(SegmentKind(kind)) {
		return "", "", 0, false
	}

	return SegmentRole(role), SegmentKind(kind), position, true
}

func consumeLiteral(text string, position int, literal string) (int, bool) {
	if !strings.HasPrefix(text[position:], literal) {
		return 0, false
	}

	return position + len(literal), true
}

func consumeQuoted(text string, position int) (string, int, bool) {
	quoted, err := strconv.QuotedPrefix(text[position:])
	if err != nil {
		return "", 0, false
	}

	value, err := strconv.Unquote(quoted)
	if err != nil {
		return "", 0, false
	}

	return value, position + len(quoted), true
}

func consumeLength(text string, position int) (int, int, bool) {
	value, next, ok := consumeQuoted(text, position)
	if !ok || value == "" || value != strings.TrimLeft(value, "+-") {
		return 0, 0, false
	}

	length, err := strconv.Atoi(value)
	if err != nil || length < 0 || strconv.Itoa(length) != value {
		return 0, 0, false
	}

	return length, next, true
}

func knownRole(role SegmentRole) bool {
	switch role {
	case SegmentRoleUser, SegmentRoleAssistant, SegmentRoleSystem, SegmentRoleOther:
		return true
	}

	return false
}

func knownKind(kind SegmentKind) bool {
	switch kind {
	case SegmentKindChat,
		SegmentKindThinking,
		SegmentKindToolCall,
		SegmentKindToolOutput,
		SegmentKindSystem,
		SegmentKindOther:
		return true
	}

	return false
}
