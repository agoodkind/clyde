package cursorjsonl

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Cursor may put the timestamp before or after attachments.
// Remove at most two following newlines to preserve the preceding line.
var userEnvelopeTimestampRe = regexp.MustCompile(`<timestamp>([^<]*)</timestamp>[ \t]*\n{0,2}`)

const (
	userQueryOpen  = "<user_query>"
	userQueryClose = "</user_query>"
)

// userEnvelopeZoneRe splits Cursor's trailing zone off the timestamp value.
// Cursor writes the zone as a UTC offset in hours, "(UTC+2)" or "(UTC-7)",
// which Go's reference layouts cannot express, so the offset is read as a
// number and applied to the wall time parsed from the rest.
var userEnvelopeZoneRe = regexp.MustCompile(`\s*\(UTC([+-])(\d{1,2})(?::(\d{2}))?\)\s*\z`)

// userEnvelopeWallLayouts are the formats Cursor writes for the date and time,
// once the zone is removed. A value in none of them yields the zero time,
// which reads the same as a turn that carried no timestamp at all.
var userEnvelopeWallLayouts = []string{
	"Monday, Jan 2, 2006, 3:04 PM",
	"Monday, Jan 2, 2006, 3:04:05 PM",
	time.RFC3339,
}

// UnwrapUserEnvelope returns the text the user typed and the time Cursor
// recorded for the turn, given one user text part as stored.
//
// It strips a single pair of query markers and preserves surrounding
// attachments. It removes only timestamps that match a known format.
//
// Example output for <user_query>hello</user_query>
//
//	"hello", zero time
func UnwrapUserEnvelope(text string) (string, time.Time) {
	stamped := time.Time{}
	remaining := text
	// Keep literal timestamp tags the user typed.
	if match := userEnvelopeTimestampRe.FindStringSubmatchIndex(remaining); match != nil {
		if parsed := parseUserEnvelopeTimestamp(remaining[match[2]:match[3]]); !parsed.IsZero() {
			stamped = parsed
			remaining = remaining[:match[0]] + remaining[match[1]:]
		}
	}

	// Only unwrap a single ordered pair. A pasted transcript can include
	// duplicate markers inside the query or in the surrounding text.
	before, rest, opened := strings.Cut(remaining, userQueryOpen)
	if !opened || strings.Contains(rest, userQueryOpen) {
		return remaining, stamped
	}

	body, after, closed := strings.Cut(rest, userQueryClose)
	if !closed || strings.Contains(before, userQueryClose) ||
		strings.Contains(after, userQueryClose) {
		return remaining, stamped
	}

	// Keep indentation and remove only the ASCII padding Cursor writes.
	body = strings.TrimPrefix(body, "\n")
	body = strings.TrimRight(body, " \t\n\f\r")

	return before + body + after, stamped
}

// parseUserEnvelopeTimestamp reads one `<timestamp>` value, returning the zero
// time for a value written in a layout this does not know. An unparsed stamp
// costs the turn its time and nothing else, because the value is removed from
// the text either way: leaving it in would keep two identical turns looking
// different, which is the reason for removing it.
func parseUserEnvelopeTimestamp(value string) time.Time {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return time.Time{}
	}

	zone := time.UTC
	if match := userEnvelopeZoneRe.FindStringSubmatch(trimmed); match != nil {
		zone = userEnvelopeZone(match[1], match[2], match[3])
		trimmed = strings.TrimSpace(trimmed[:len(trimmed)-len(match[0])])
	}

	for _, layout := range userEnvelopeWallLayouts {
		if parsed, err := time.ParseInLocation(layout, trimmed, zone); err == nil {
			return parsed
		}
	}

	return time.Time{}
}

// userEnvelopeZone builds the location for one parsed "(UTC+2)" suffix. The
// sign and hour always appear; the minutes appear only in zones that need
// them, so an absent minutes group counts as zero.
//
// Both numbers come from digit-only capture groups in [userEnvelopeZoneRe],
// so neither conversion can fail and neither error is checked.
func userEnvelopeZone(sign, hours, minutes string) *time.Location {
	offsetHours, _ := strconv.Atoi(hours)
	offsetMinutes := 0
	if minutes != "" {
		offsetMinutes, _ = strconv.Atoi(minutes)
	}

	seconds := offsetHours*3600 + offsetMinutes*60
	if sign == "-" {
		seconds = -seconds
	}

	return time.FixedZone("UTC"+sign+hours, seconds)
}
