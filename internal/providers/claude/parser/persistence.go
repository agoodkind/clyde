package parser

import "regexp"

var summaryToolsTag = regexp.MustCompile(
	`(?i)<[\s\p{Z}\x{FEFF}\x0b]*(?:/[\s\p{Z}\x{FEFF}\x0b]*)?tools-used-before-summary\b`,
)

// persistV2 applies the injector's summary escaping and Claude Code's
// newline formatting. Version 2 summaries preserve carriage returns.
func persistV2(source string) persistedRendering {
	escaped, offsets := escapeSummaryClose(source)
	matches := summaryToolsTag.FindAllIndex(escaped, -1)
	if len(matches) == 0 {
		return collapseLineFeeds(escaped, offsets)
	}

	out := make([]byte, 0, len(escaped)+len(matches)*3)
	positions := make([]int32, 0, cap(out))
	start := 0

	for _, match := range matches {
		tagStart := match[0]
		out = append(out, escaped[start:tagStart]...)
		positions = append(positions, offsets[start:tagStart]...)
		out = append(out, "&lt;"...)

		for range len("&lt;") {
			positions = append(positions, offsets[tagStart])
		}

		start = tagStart + 1
	}

	out = append(out, escaped[start:]...)
	positions = append(positions, offsets[start:]...)

	return collapseLineFeeds(out, positions)
}
