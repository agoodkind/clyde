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
	return segmentRolePrefix + strconv.Quote(string(segment.Role)) +
		segmentKindPrefix + strconv.Quote(string(segment.Kind)) + segmentHeaderEnd +
		segment.Text + boundary.footer()
}

// EncodeTranscript writes the format header and segments.
//
// The splitter uses its selected boundary for the entire retained text.
//
//	body := boundary.EncodeTranscript(retained)
//	fmt.Println(strings.HasPrefix(body, boundary.Header())) // true
func (boundary Boundary) EncodeTranscript(segments []Segment) string {
	return encodeTranscript(segments, boundary.Header(), boundary.EncodeSegment)
}

func (boundary Boundary) footer() string {
	return "\n" + boundaryTagPrefix + strconv.Itoa(int(boundary)) + ">"
}

// EncodeTranscript selects a boundary and encodes the transcript body.
//
// Use it when the complete set of segments is available before encoding.
//
//	body := EncodeTranscript(segments)
//	fmt.Println(len(body) > 0) // true
func EncodeTranscript(segments []Segment) string {
	texts := make([]string, len(segments))
	for index, segment := range segments {
		texts[index] = segment.Text
	}

	return SelectBoundary(texts).EncodeTranscript(segments)
}

func encodeTranscript(segments []Segment, header string, encode func(Segment) string) string {
	if len(segments) == 0 {
		return ""
	}

	var builder strings.Builder
	builder.WriteString(header)
	builder.WriteByte('\n')

	for index, segment := range segments {
		if index > 0 {
			builder.WriteString(segmentSeparator)
		}

		builder.WriteString(encode(segment))
	}

	return builder.String()
}

// FramedTranscript wraps the encoded segments in transcript tags.
//
// The wrapper marks the start and end of the transcript inside summary prose.
//
//	framed := FramedTranscript(segments)
//	fmt.Println(strings.HasPrefix(framed, PreCompactionTranscriptOpen)) // true
func FramedTranscript(segments []Segment) string {
	return wrapTranscript(EncodeTranscript(segments))
}

func wrapTranscript(body string) string {
	if body == "" {
		return ""
	}

	return PreCompactionTranscriptOpen + "\n" + body + "\n" + PreCompactionTranscriptClose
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
