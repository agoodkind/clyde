package parser

import (
	"strings"

	"goodkind.io/clyde/internal/reorienttag"
)

// frameSourceKey identifies source blocks that can match a version 2 header.
type frameSourceKey struct {
	role   reorienttag.SegmentRole
	kind   reorienttag.SegmentKind
	length int
}

// frameSources records the earliest offset for each distinct source block.
type frameSources map[frameSourceKey]map[string]int64

func (resolver *legacyResolver) frameSources() (frameSources, error) {
	if resolver.frames != nil {
		return resolver.frames, nil
	}

	sources := make(frameSources)

	for _, record := range resolver.reader.index.records {
		if err := sources.addRecord(resolver.reader, record.span); err != nil {
			return nil, err
		}
	}

	for _, span := range resolver.reader.index.blobs {
		if err := sources.addRecord(resolver.reader, span); err != nil {
			return nil, err
		}
	}

	resolver.frames = sources

	return sources, nil
}

func (sources frameSources) addRecord(reader *provenanceReader, span lineSpan) error {
	raw, err := reader.lineMessage(span)
	if err != nil {
		return err
	}

	request, err := decodeSnapshotRequest([]resolvedMessage{
		{raw: raw, source: resolvedSourceGroup},
	})
	if err != nil {
		return err
	}

	message := request.Messages[0]
	for _, segment := range message.Segments {
		if strings.TrimSpace(segment.Text) == "" {
			continue
		}

		key := frameSourceKey{
			role:   legacySegmentRole(message.Role),
			kind:   legacySegmentKind(message.Role, segment.Kind),
			length: len(segment.Text),
		}
		if sources[key] == nil {
			sources[key] = make(map[string]int64)
		}

		if previous, seen := sources[key][segment.Text]; !seen || span.offset < previous {
			sources[key][segment.Text] = span.offset
		}
	}

	return nil
}

type matchedFrame struct {
	original    string
	frame       string
	storedBytes int
}

func (sources frameSources) match(
	key frameSourceKey,
	stored string,
	before int64,
	partial bool,
) (matchedFrame, bool) {
	var matched matchedFrame
	check := func(originals map[string]int64) bool {
		for original, offset := range originals {
			head := len(original) - key.length
			if offset >= before || !isRuneBoundary(original, head) {
				continue
			}

			frame := reorienttag.EncodeSegmentV2(reorienttag.Segment{
				Role: key.role,
				Kind: key.kind,
				Text: original[head:],
			})
			candidate := persistV2(frame).text
			if !strings.HasPrefix(stored, candidate) {
				continue
			}

			if matched.frame != "" && matched.original != original {
				return false
			}

			matched = matchedFrame{original: original, frame: frame, storedBytes: len(candidate)}
		}

		return true
	}
	if !check(sources[key]) {
		return matched, false
	}

	if partial {
		for other, originals := range sources {
			if other.role == key.role && other.kind == key.kind && other.length > key.length &&
				!check(originals) {
				return matched, false
			}
		}
	}

	return matched, matched.frame != ""
}
