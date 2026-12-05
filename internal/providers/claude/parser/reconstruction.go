package parser

import (
	"strconv"
	"strings"

	"goodkind.io/clyde/internal/reorienttag"
)

const v2TranscriptOpen = reorienttag.PreCompactionTranscriptOpen + "\n" + reorienttag.TranscriptFormatMarkerV2 + "\n"

// decomposeV2 verifies the entire saved wrapper against typed source records.
// Only the first retained segment may start partway through its original text.
func (resolver *legacyResolver) decomposeV2(
	uuid string,
	content string,
	start int,
) (*legacyDecomposition, error) {
	match, err := resolver.matchV2(uuid, content, start)
	if err != nil {
		if parent, ok := resolver.parentSummaryResolver(uuid, content); ok {
			return parent.decompose(uuid)
		}

		return nil, err
	}

	return resolver.buildDecomposition(uuid, content, match), nil
}

func (resolver *legacyResolver) matchV2(uuid, content string, start int) (legacyMatch, error) {
	var empty legacyMatch
	sources, err := resolver.frameSources()
	if err != nil {
		return empty, err
	}

	before := resolver.reader.index.summaries[uuid].span.offset
	bodyStart := start + len(reorienttag.PreCompactionTranscriptOpen) + 1
	pos := start + len(v2TranscriptOpen)
	var source strings.Builder
	source.WriteString(reorienttag.TranscriptFormatMarkerV2 + "\n")
	var pieces []renderPiece

	for {
		role, kind, length, headerValid := reorienttag.ParseSegmentHeaderV2(content[pos:])
		if !headerValid {
			return empty, newResolutionError(
				"compact summary "+uuid,
				"invalid version 2 segment header",
			)
		}

		key := frameSourceKey{role: role, kind: kind, length: length}
		match, found := sources.match(key, content[pos:], before, len(pieces) == 0)
		if !found {
			return empty, newResolutionError(
				"compact summary "+uuid,
				"original records do not uniquely reproduce version 2 segment "+strconv.Itoa(
					len(pieces)+1,
				),
			)
		}

		first := source.Len() + strings.IndexByte(match.frame, '\n') + 1
		pieces = append(
			pieces,
			renderPiece{
				sourceStart: first,
				sourceEnd:   first + length,
				framing:     false,
				message:     len(pieces),
				segment:     0,
				role:        role,
				kind:        kind,
				fullText:    match.original,
				headBytes:   len(match.original) - length,
			},
		)
		source.WriteString(match.frame)
		pos += match.storedBytes
		if strings.HasPrefix(content[pos:], "\n"+reorienttag.PreCompactionTranscriptClose) {
			break
		}

		if !strings.HasPrefix(content[pos:], legacySegmentSeparator) {
			return empty, newResolutionError(
				"compact summary "+uuid,
				"version 2 segment separator does not match",
			)
		}

		source.WriteString(legacySegmentSeparator)
		pos += len(legacySegmentSeparator)
	}

	rendering := legacyRendering{source: source.String(), pieces: pieces}
	persisted := persistV2(rendering.source)
	if reorienttag.ContainsTranscriptWrapper(content[:start]) ||
		reorienttag.ContainsTranscriptWrapper(
			content[pos+1+len(reorienttag.PreCompactionTranscriptClose):],
		) ||
		persisted.text != content[bodyStart:pos] {
		return empty, newResolutionError(
			"compact summary "+uuid,
			"original records do not reproduce the entire version 2 transcript",
		)
	}

	return legacyMatch{
		bodyStart: bodyStart,
		bodyEnd:   pos,
		rendering: rendering,
		persisted: persisted,
	}, nil
}
