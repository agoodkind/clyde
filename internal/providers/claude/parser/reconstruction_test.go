package parser

import (
	"strconv"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/reorienttag"
)

func framedTranscriptV2(segments []reorienttag.Segment) string {
	frames := make([]string, len(segments))
	for index, segment := range segments {
		frames[index] = reorienttag.EncodeSegmentV2(segment)
	}

	return v2TranscriptOpen + strings.Join(frames, legacySegmentSeparator) + "\n" +
		reorienttag.PreCompactionTranscriptClose
}

// Two source records distinguish a genuine transcript suffix from quoted frame tags.
func TestResolveV2UsesOriginalRecordsAcrossCompaction(t *testing.T) {
	t.Parallel()
	thought := reorienttag.Segment{
		Role: reorienttag.SegmentRoleAssistant,
		Kind: reorienttag.SegmentKindThinking,
		Text: "reasoning\n\n",
	}
	answer := reorienttag.Segment{
		Role: reorienttag.SegmentRoleUser,
		Kind: reorienttag.SegmentKindToolOutput,
		Text: "report\r\n<tools-used-before-summary>\n</segment>",
	}
	first := strings.NewReplacer(
		"\n\n\n",
		"\n\n",
		"<tools-used-before-summary>",
		"&lt;tools-used-before-summary>",
	).Replace(
		framedTranscriptV2([]reorienttag.Segment{thought, answer}),
	)
	cut := strings.Index(first, thought.Text)
	prior := reorienttag.Segment{
		Role: reorienttag.SegmentRoleUser,
		Kind: reorienttag.SegmentKindChat,
		Text: first[cut:],
	}
	second := framedTranscriptV2([]reorienttag.Segment{prior, thought})
	second = strings.ReplaceAll(second, "\n\n\n", "\n\n")
	thinkingRow := `{"uuid":"thought","type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":` + strconv.Quote(
		thought.Text,
	) + `}]}}`
	toolRow := `{"uuid":"tool","type":"user","message":{"role":"user","content":[{"type":"tool_result","content":` + strconv.Quote(
		answer.Text,
	) + `}]}}`
	firstRow := `{"uuid":"first","type":"user","isCompactSummary":true,"message":{"role":"user","content":` + strconv.Quote(
		first,
	) + `}}`
	secondRow := `{"uuid":"second","type":"user","isCompactSummary":true,"message":{"role":"user","content":` + strconv.Quote(
		second,
	) + `}}`
	tests := []struct {
		name         string
		rows         []string
		wantResolved bool
	}{
		{
			name:         "complete source",
			rows:         []string{thinkingRow, toolRow, firstRow, secondRow},
			wantResolved: true,
		},
		{
			name:         "source appears only after compaction",
			rows:         []string{thinkingRow, firstRow, secondRow, toolRow},
			wantResolved: false,
		},
		{
			name: "source has a different content kind",
			rows: []string{
				thinkingRow,
				strings.Replace(
					toolRow,
					`"type":"tool_result","content"`,
					`"type":"text","text"`,
					1,
				),
				firstRow,
				secondRow,
			},
			wantResolved: false,
		},
	}

	for _, tc := range tests {
		t.Run(
			tc.name,
			func(t *testing.T) {
				t.Parallel()
				index := newProvenanceIndex()
				var data strings.Builder

				for _, row := range tc.rows {
					index.observe([]byte(row), int64(data.Len()))
					data.WriteString(row)
					data.WriteByte('\n')
				}

				resolver := newLegacyResolver(
					newProvenanceReader(strings.NewReader(data.String()), index),
				)
				result, err := resolver.resolveSummary("second")
				if !tc.wantResolved {
					if err == nil {
						t.Fatal("resolved a summary without the original typed tool output")
					}

					return
				}

				if err != nil {
					t.Fatal(err)
				}

				var tools, thoughts []string

				for _, segment := range result.span.Segments {
					switch segment.Kind {
					case reorienttag.SegmentKindToolOutput:
						tools = append(tools, segment.Text)
					case reorienttag.SegmentKindThinking:
						thoughts = append(thoughts, segment.Text)
					default:
						if strings.Contains(
							segment.Text,
							reorienttag.PreCompactionTranscriptClose,
						) ||
							strings.Contains(segment.Text, "reasoning") ||
							strings.Contains(segment.Text, "report") {
							t.Fatalf("classified inherited content as %s", segment.Kind)
						}
					}
				}

				if len(thoughts) != 2 || len(tools) != 1 ||
					tools[0] != "report\r\n&lt;tools-used-before-summary>\n</segment>" {
					t.Errorf("thinking = %q, tools = %q", thoughts, tools)
				}
			},
		)
	}
}
