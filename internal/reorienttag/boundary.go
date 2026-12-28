package reorienttag

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	formatV3Prefix    = "<clyde-transcript-format version=\"3\" boundary="
	boundaryTagPrefix = "</segment:"
	// quoteBufferBytes is the stack space for one quoted role or kind.
	quoteBufferBytes = 32
)

const boundaryPattern = boundaryTagPrefix + `[0-9]+>|` + formatV3Prefix + `"[0-9]+"/>`

var boundaryTags = regexp.MustCompile(boundaryPattern)

// Boundary identifies a closing tag absent from every source segment.
type Boundary int

// SelectBoundary picks a marker absent from every supplied text.
//
// A quoted transcript can contain its own header and closing tags. Exclude
// their boundary numbers before encoding the enclosing transcript.
//
//	boundary := SelectBoundary([]string{"quoted </segment:0>"})
//	fmt.Println(boundary) // 1
func SelectBoundary(texts []string) Boundary {
	used := make(map[Boundary]bool)

	for _, text := range texts {
		scanBoundaries(
			text,
			func(boundary Boundary, _ boundaryMarker) {
				used[boundary] = true
			},
		)
	}

	var boundary Boundary

	for used[boundary] {
		boundary++
	}

	return boundary
}

// Header records the boundary number in the format marker.
//
// The writer places this header on the first line inside the transcript.
//
//	<clyde-transcript-format version="3" boundary="0"/>
func (boundary Boundary) Header() string {
	return formatV3Prefix + strconv.Quote(strconv.Itoa(int(boundary))) + "/>"
}

// EncodeSegment writes one segment using the selected boundary.
//
// The reader uses the number on the closing tag to distinguish it from
// tags in the text.
//
//	<segment role="user" kind="chat">
//	hello
//	</segment:0>
func (boundary Boundary) EncodeSegment(segment Segment) string {
	footer := boundary.footer()

	var builder strings.Builder
	builder.Grow(segmentLength(segment, footer))
	writeSegment(&builder, segment, footer)

	return builder.String()
}

// EncodeTranscript writes the format header and segments.
//
// The splitter uses its selected boundary for the entire retained text.
//
//	body := boundary.EncodeTranscript(retained)
//	fmt.Println(strings.HasPrefix(body, boundary.Header())) // true
func (boundary Boundary) EncodeTranscript(segments []Segment) string {
	body := boundary.newTranscriptBody(segments)

	var builder strings.Builder
	builder.Grow(body.length())
	body.write(&builder)

	return builder.String()
}

func (boundary Boundary) footer() string {
	return "\n" + boundaryTagPrefix + strconv.Itoa(int(boundary)) + ">"
}

// transcriptBody stores the parts of an encoded transcript body.
type transcriptBody struct {
	header   string
	footer   string
	segments []Segment
}

func (boundary Boundary) newTranscriptBody(segments []Segment) transcriptBody {
	return transcriptBody{
		header:   boundary.Header(),
		footer:   boundary.footer(),
		segments: segments,
	}
}

// length returns the number of bytes that write adds.
func (body transcriptBody) length() int {
	if len(body.segments) == 0 {
		return 0
	}

	total := len(body.header) + len("\n") + (len(body.segments)-1)*len(segmentSeparator)
	for _, segment := range body.segments {
		total += segmentLength(segment, body.footer)
	}

	return total
}

func (body transcriptBody) write(builder *strings.Builder) {
	if len(body.segments) == 0 {
		return
	}

	builder.WriteString(body.header)
	builder.WriteByte('\n')

	for index, segment := range body.segments {
		if index > 0 {
			builder.WriteString(segmentSeparator)
		}

		writeSegment(builder, segment, body.footer)
	}
}

func segmentLength(segment Segment, footer string) int {
	return len(segmentRolePrefix) + quotedLength(string(segment.Role)) +
		len(segmentKindPrefix) + quotedLength(string(segment.Kind)) +
		len(segmentHeaderEnd) + len(segment.Text) + len(footer)
}

func writeSegment(builder *strings.Builder, segment Segment, footer string) {
	builder.WriteString(segmentRolePrefix)
	writeQuoted(builder, string(segment.Role))
	builder.WriteString(segmentKindPrefix)
	writeQuoted(builder, string(segment.Kind))
	builder.WriteString(segmentHeaderEnd)
	builder.WriteString(segment.Text)
	builder.WriteString(footer)
}

func quotedLength(value string) int {
	var buffer [quoteBufferBytes]byte

	return len(strconv.AppendQuote(buffer[:0], value))
}

func writeQuoted(builder *strings.Builder, value string) {
	var buffer [quoteBufferBytes]byte

	builder.Write(strconv.AppendQuote(buffer[:0], value))
}

func selectSegmentBoundary(segments []Segment) Boundary {
	texts := make([]string, len(segments))
	for index, segment := range segments {
		texts[index] = segment.Text
	}

	return SelectBoundary(texts)
}

// TranscriptFrame is a transcript that is ready to write between its tags.
//
// A caller adds the lengths of several frames, grows one builder, and writes
// each frame into it. A frame without segments writes no bytes.
type TranscriptFrame struct {
	body transcriptBody
}

// NewTranscriptFrame selects a boundary for the segments.
//
// The frame refers to segments until the last write. The caller must not
// change them before that write.
//
// Example segments:
//
//	[]Segment{{Role: "user", Kind: "chat", Text: "hello"}}
//
// Bytes that Write adds:
//
//	<pre-compaction-transcript>
//	<clyde-transcript-format version="3" boundary="0"/>
//	<segment role="user" kind="chat">
//	hello
//	</segment:0>
//	</pre-compaction-transcript>
func NewTranscriptFrame(segments []Segment) TranscriptFrame {
	return TranscriptFrame{body: selectSegmentBoundary(segments).newTranscriptBody(segments)}
}

// Len returns the exact number of bytes that Write adds.
//
// The result is 0 for a frame without segments. Otherwise it includes the tags
// and the line ends beside them.
//
// Example result for one user chat segment with the text "hello":
//
//	161
func (frame TranscriptFrame) Len() int {
	length := frame.body.length()
	if length == 0 {
		return 0
	}

	return len(PreCompactionTranscriptOpen) + len("\n") + length + len("\n") +
		len(PreCompactionTranscriptClose)
}

// Write adds the wrapped transcript to builder.
//
// It does not allocate when the builder has Len free bytes.
//
// Example bytes for one user chat segment with the text "hello":
//
//	<pre-compaction-transcript>
//	<clyde-transcript-format version="3" boundary="0"/>
//	<segment role="user" kind="chat">
//	hello
//	</segment:0>
//	</pre-compaction-transcript>
func (frame TranscriptFrame) Write(builder *strings.Builder) {
	if len(frame.body.segments) == 0 {
		return
	}

	builder.WriteString(PreCompactionTranscriptOpen)
	builder.WriteByte('\n')
	frame.body.write(builder)
	builder.WriteByte('\n')
	builder.WriteString(PreCompactionTranscriptClose)
}

// FramedTranscript wraps the encoded segments in transcript tags.
//
// The wrapper marks the start and end of the transcript inside summary prose.
//
//	framed := FramedTranscript(segments)
//	fmt.Println(strings.HasPrefix(framed, PreCompactionTranscriptOpen)) // true
func FramedTranscript(segments []Segment) string {
	frame := NewTranscriptFrame(segments)

	var builder strings.Builder
	builder.Grow(frame.Len())
	frame.Write(&builder)

	return builder.String()
}

func parseBoundary(text string, position int) (Boundary, int, bool) {
	position, found := consumeLiteral(text, position, formatV3Prefix)
	if !found {
		return 0, 0, false
	}

	number, position, found := consumeLength(text, position)
	if !found {
		return 0, 0, false
	}

	next, found := consumeLiteral(text, position, "/>\n")

	return Boundary(number), next, found
}

// A marker can open a new transcript or close a segment. An intervening
// format header with the same boundary rules out a missing segment footer.
type boundaryMarker struct {
	start   int
	end     int
	closing bool
}

type (
	boundaryMarkers []boundaryMarker
	boundaryIndex   map[Boundary]boundaryMarkers
)

func indexBoundaries(text string) boundaryIndex {
	markers := make(boundaryIndex)
	scanBoundaries(
		text,
		func(boundary Boundary, marker boundaryMarker) {
			markers[boundary] = append(markers[boundary], marker)
		},
	)

	return markers
}

func scanBoundaries(text string, visit func(Boundary, boundaryMarker)) {
	for _, match := range boundaryTags.FindAllStringIndex(text, -1) {
		tag := text[match[0]:match[1]]
		number, closing := strings.CutPrefix(tag, boundaryTagPrefix)
		if closing {
			number = strings.TrimSuffix(number, ">")
		} else {
			number = strings.TrimPrefix(tag, formatV3Prefix+`"`)
			number = strings.TrimSuffix(number, `"/>`)
		}

		boundary, err := strconv.Atoi(number)
		if err == nil && strconv.Itoa(boundary) == number {
			marker := boundaryMarker{start: match[0], end: match[1], closing: closing}
			visit(Boundary(boundary), marker)
		}
	}
}

func (markers boundaryMarkers) readText(text string, position int) (string, int, bool) {
	position, found := consumeLiteral(text, position, segmentHeaderEnd)
	if !found {
		return "", 0, false
	}

	index, _ := slices.BinarySearchFunc(markers, position, compareMarkerStart)
	if index == len(markers) {
		return "", 0, false
	}

	marker := markers[index]
	if !marker.closing || marker.start <= position || text[marker.start-1] != '\n' {
		return "", 0, false
	}

	return text[position : marker.start-1], marker.end, true
}

func compareMarkerStart(marker boundaryMarker, target int) int {
	return cmp.Compare(marker.start, target)
}
