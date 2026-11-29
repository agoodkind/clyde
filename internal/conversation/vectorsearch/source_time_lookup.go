package vectorsearch

import (
	"slices"
	"strings"
	"time"

	"goodkind.io/clyde/internal/conversation/semsearch"
	"goodkind.io/clyde/internal/transcript"
	"goodkind.io/lm-semantic-search/collection"
)

// sourceTimeLookup indexes source text, tool calls, and thinking by role and
// content.
type sourceTimeLookup struct {
	texts    *transcript.SourceTimeIndex
	thinking map[string][]int64
	// fields indexes source text and thinking by role and family kind.
	fields               map[string][]sourceField
	matchText            func(role string, text string) string
	toolCalls            []SourceToolTime
	toolCallsComplete    bool
	missingNativeRecords int
	groupedUsers         []transcript.UserTurn
	actualUsers          []transcript.UserTurn
	transcript           SourceTranscript
	toolBindings         map[string]toolBinding
	emptySource          bool
	corrections          map[string]TimestampCorrectionGuard
	// storedDates lists known stored conversation row dates and their message positions.
	storedDates []storedDate
	// boundedDates stores dates that used composer times as a bound.
	boundedDates map[int64]bool
}

type toolBinding struct {
	call       SourceToolTime
	reason     string
	component  bool
	projection string
}

// sourceField stores source text and its timestamp.
type sourceField struct {
	text          string
	timestampUnix int64
}

func newSourceTimeLookup(source TimestampSourceRepairSource) sourceTimeLookup {
	lookup := sourceTimeLookup{
		texts:                nil,
		thinking:             map[string][]int64{},
		fields:               map[string][]sourceField{},
		matchText:            source.MatchText,
		toolCalls:            source.ToolCalls,
		toolCallsComplete:    source.ToolCallsComplete,
		missingNativeRecords: source.MissingNativeRecords,
		toolBindings:         map[string]toolBinding{},
		groupedUsers:         source.GroupedUsers,
		actualUsers:          source.ActualUsers,
		transcript:           source.Transcript,
		emptySource: len(source.Documents) == 0 && len(source.CopyDocuments) == 0 &&
			len(source.ToolCalls) == 0,
		corrections:  source.Corrections,
		storedDates:  nil,
		boundedDates: make(map[int64]bool, len(source.ComposerBoundedDates)),
	}
	for _, stamp := range source.ComposerBoundedDates {
		lookup.boundedDates[stamp] = true
	}

	entries := lookup.indexDocuments(source.Documents)
	copies := lookup.indexDocuments(source.CopyDocuments)
	lookup.texts = transcript.NewSourceTimeIndex(entries, copies)

	return lookup
}

// indexDocuments indexes document text and thinking and returns text entries.
func (lookup sourceTimeLookup) indexDocuments(
	docs []semsearch.SemDoc,
) []transcript.SourceTimeEntry {
	entries := make([]transcript.SourceTimeEntry, 0, len(docs))
	for _, doc := range docs {
		stamp := time.Time{}
		if doc.TimestampUnix != missingTimestampUnix {
			stamp = time.Unix(doc.TimestampUnix, 0).UTC()
		}

		entries = append(
			entries,
			transcript.SourceTimeEntry{Role: doc.Role, Text: doc.Text, Timestamp: stamp},
		)
		if strings.TrimSpace(doc.Text) != "" {
			key := sourceRepairKey(doc.Role, conversationTextFamily)
			lookup.fields[key] = append(
				lookup.fields[key],
				sourceField{text: doc.Text, timestampUnix: doc.TimestampUnix},
			)
		}

		if strings.TrimSpace(doc.Thinking) != "" {
			key := sourceRepairKey(doc.Role, conversationThinkingFamily)
			lookup.fields[key] = append(
				lookup.fields[key],
				sourceField{text: doc.Thinking, timestampUnix: doc.TimestampUnix},
			)
		}

		if thinking := strings.TrimSpace(doc.Thinking); thinking != "" {
			key := sourceRepairKey(doc.Role, thinking)
			lookup.thinking[key] = append(lookup.thinking[key], doc.TimestampUnix)
		}
	}

	return entries
}

func (lookup sourceTimeLookup) isTarget(row collection.StoredRow) bool {
	if lookup.corrections != nil {
		_, listed := lookup.corrections[row.ID]

		return listed
	}

	return rowHasZeroTime(row)
}

func sourceRepairKey(role string, content string) string {
	return role + sourceRepairKeySeparator + strings.TrimSpace(content)
}

// familyCandidates returns matching source dates and reports whether a match
// joins source messages or uses text after leading context blocks. It tries
// the stored text, then the normalized stored text, then normalized user text
// without leading blocks.
func (lookup sourceTimeLookup) familyCandidates(
	familyKind string,
	role string,
	text string,
) ([]int64, bool, bool) {
	if familyKind == conversationThinkingFamily {
		return lookup.thinking[sourceRepairKey(role, text)], false, false
	}

	matches := lookup.texts.TextCandidates(role, text)
	normalized := text
	if lookup.matchText != nil {
		normalized = lookup.matchText(role, text)
	}

	if len(matches) == 0 && lookup.matchText != nil {
		matches = lookup.texts.TextCandidates(role, normalized)
	}

	contextMatch := false
	if len(matches) == 0 && familyKind == conversationTextFamily &&
		strings.EqualFold(role, storedUserRole) {
		if stripped, found := stripLeadingContextBlocks(normalized); found {
			matches = lookup.texts.TextCandidates(role, stripped)
			contextMatch = len(matches) > 0
		}
	}

	candidates := make([]int64, 0, len(matches))
	combined := false

	for _, match := range matches {
		if match.Combined {
			combined = true

			continue
		}

		if match.Timestamp.IsZero() {
			candidates = append(candidates, missingTimestampUnix)

			continue
		}

		candidates = append(candidates, match.Timestamp.Unix())
	}

	return candidates, combined, contextMatch
}

// fragmentCandidates returns source timestamps matching a stored row fragment.
func (lookup sourceTimeLookup) fragmentCandidates(
	familyKind string,
	role string,
	row collection.StoredRow,
) []int64 {
	fields := lookup.fields[sourceRepairKey(role, familyKind)]
	candidates := make([]int64, 0)
	if row.SplitPartRecorded && row.SplitPart > 0 {
		offset := int(row.SplitPart) - 1

		for _, field := range fields {
			if offset+len(row.Content) <= len(field.text) &&
				field.text[offset:offset+len(row.Content)] == row.Content {
				candidates = append(candidates, field.timestampUnix)
			}
		}

		return candidates
	}

	fragment := row.Content
	if familyKind == conversationTextFamily && lookup.matchText != nil {
		fragment = lookup.matchText(role, fragment)
	}

	fragment = strings.TrimSpace(fragment)
	if fragment == "" {
		return nil
	}

	for _, field := range fields {
		if strings.TrimSpace(field.text) == fragment {
			candidates = append(candidates, field.timestampUnix)
		}
	}

	return candidates
}

func (lookup sourceTimeLookup) fragmentContained(
	familyKind string,
	role string,
	row collection.StoredRow,
) bool {
	fragment := row.Content
	if familyKind == conversationTextFamily && lookup.matchText != nil {
		fragment = lookup.matchText(role, fragment)
	}

	fragment = strings.TrimSpace(fragment)
	if fragment == "" {
		return false
	}

	for _, field := range lookup.fields[sourceRepairKey(role, familyKind)] {
		if strings.Contains(field.text, fragment) {
			return true
		}
	}

	return false
}

// distinctCandidates sorts and deduplicates timestamps and identifies undated
// matches.
func distinctCandidates(candidates []int64) ([]int64, bool) {
	distinct := slices.Clone(candidates)
	slices.Sort(distinct)
	distinct = slices.Compact(distinct)
	if len(distinct) == 1 && distinct[0] == missingTimestampUnix {
		return nil, true
	}

	return distinct, false
}
