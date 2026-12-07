package reorienttag

func FramedTranscriptV2(segments []Segment) string {
	return wrapTranscript(encodeTranscript(segments, TranscriptFormatMarkerV2, EncodeSegmentV2))
}
