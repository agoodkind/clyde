package parser

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"strconv"
	"strings"

	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/reorienttag"
	"goodkind.io/clyde/internal/transcript"
)

// The functions in this file parse a transcript with a new buffer, a new
// entry, and separate copies for each line. The equality tests and the
// benchmarks compare the parser with them.

func referenceParseOptions(
	opts conversation.LoadOptions,
	tally *transcript.HarnessStrips,
) parseOptions {
	return parseOptions{
		PreserveSystemPrompts: opts.IncludeSystemPrompts,
		IncludeSystemMessages: opts.IncludeSystemMessages,
		IncludeInjected:       opts.IncludeInjected,
		Tally:                 tally,
	}
}

func referenceLoad(path string, opts conversation.LoadOptions) ([]transcript.Message, error) {
	file, err := openTranscriptFile(path)
	if err != nil {
		return nil, err
	}

	defer func() { _ = file.Close() }()

	parseOpts := referenceParseOptions(opts, opts.HarnessTally)
	provenance := newProvenanceIndex()
	reader := bufio.NewReader(file)

	var (
		messages []transcript.Message
		results  []claudeToolResult
		offset   int64
	)

	for {
		line, readErr := reader.ReadBytes('\n')
		if trimmed := trimLine(line); len(trimmed) > 0 {
			message, lineResults, ok := referenceParseLine(trimmed, parseOpts)
			results = append(results, lineResults...)
			if ok {
				messages = append(messages, message)
			}

			if opts.ResolveInjectedTranscripts {
				provenance.observe(trimmed, offset)
			}
		}

		offset += int64(len(line))
		if errors.Is(readErr, io.EOF) {
			break
		}

		if readErr != nil {
			return nil, readErr
		}
	}

	if opts.ResolveInjectedTranscripts {
		resolveLegacyTranscripts(file, provenance, messages, parseOpts)
	}

	if opts.IncludeToolOutputs {
		attachToolResults(messages, results)
	}

	return messages, nil
}

func referenceLoadLines(
	file io.Reader,
	point conversation.ResumePoint,
	digest hash.Hash,
	opts conversation.LoadOptions,
) (conversation.ResumedMessages, error) {
	var loaded conversation.ResumedMessages
	reader := bufio.NewReaderSize(file, resumeReadBytes)
	add := func(
		messages []transcript.Message,
		line []byte,
		tally *transcript.HarnessStrips,
	) []transcript.Message {
		trimmed := trimLine(line)
		if len(trimmed) == 0 {
			return messages
		}

		message, _, ok := referenceParseLine(trimmed, referenceParseOptions(opts, tally))
		if !ok {
			return messages
		}

		return append(messages, message)
	}

	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			loaded.ParsedLines++
		}

		if errors.Is(readErr, io.EOF) {
			loaded.Trailing = add(loaded.Trailing, line, &loaded.TrailingStrips)
			loaded.Next = conversation.ResumePoint{
				CompleteOffset: point.CompleteOffset,
				MessageCount:   point.MessageCount + len(loaded.Complete),
				Digest:         [sha256.Size]byte(digest.Sum(nil)),
			}

			return loaded, nil
		}

		if readErr != nil {
			return loaded, readErr
		}

		loaded.Complete = add(loaded.Complete, line, &loaded.CompleteStrips)
		_, _ = digest.Write(line)
		point.CompleteOffset += int64(len(line))
	}
}

func referenceParseLine(
	line []byte,
	opts parseOptions,
) (transcript.Message, []claudeToolResult, bool) {
	var entry TranscriptEntry
	if err := DecodeTranscriptEntry(line, &entry); err != nil {
		return emptyMessage(), nil, false
	}

	if entry.Type == EntryTypeSystem {
		if !opts.IncludeSystemMessages {
			return emptyMessage(), nil, false
		}

		message, ok := parseSystemEntry(&entry)

		return message, nil, ok
	}

	if entry.Type != EntryTypeUser && entry.Type != EntryTypeAssistant ||
		len(entry.Message) == 0 {
		return emptyMessage(), nil, false
	}

	var raw rawMessage
	if err := json.Unmarshal(entry.Message, &raw); err != nil {
		return emptyMessage(), nil, false
	}

	message := emptyMessage()
	message.UUID = entry.UUID
	message.ParentUUID = entry.ParentUUID
	message.LogicalParentUUID = entry.LogicalParentUUID
	message.Role = string(entry.Type)
	message.Visibility = messageVisibility(entry.IsMeta, entry.IsVisibleInTranscriptOnly)
	message.Timestamp = entry.Timestamp.Time

	if entry.Type == EntryTypeAssistant {
		parseAssistantBlocks(&message, raw.Content)

		return message, nil, message.Text != "" || message.HasTools || message.Thinking != ""
	}

	content := referenceUserContent(raw.Content)
	if content.Text == "" {
		return emptyMessage(), content.Results, false
	}

	if !entry.IsCompactSummary {
		message.Text = strings.TrimSpace(referenceStripUserText(content.Text, opts))
	} else {
		message.Text = strings.TrimSpace(referenceStripSummaryText(content.Text, opts))
		message.Compaction = claudeSummaryMetadata(
			referenceClone(entry.SummarizeMetadata),
			referenceClone(entry.Message),
			referenceClone(raw.Content),
			message.Text,
		)
		item := message.Compaction.ContextItems[0].Message
		item.Content[0].Raw = referenceClone(raw.Content)
		item.ContentRaw = referenceClone(raw.Content)
	}

	return message, content.Results, message.Text != ""
}

func referenceClone(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}

	return append(json.RawMessage(nil), raw...)
}

func referenceUserContent(raw json.RawMessage) userContent {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return userContent{Text: strings.TrimSpace(text), Results: nil}
	}

	var blocks []contentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return userContent{Text: "", Results: nil}
	}

	content := userContent{Text: "", Results: nil}

	var parts []string

	for _, block := range blocks {
		switch contentBlockType(block.Type) {
		case contentBlockText:
			if trimmed := strings.TrimSpace(block.Text); trimmed != "" {
				parts = append(parts, trimmed)
			}
		case contentBlockToolResult:
			content.Results = append(content.Results, block.toolResult())
		case contentBlockThinking, contentBlockToolUse:
		}
	}

	content.Text = strings.Join(parts, "\n")

	return content
}

func referenceStripUserText(text string, opts parseOptions) string {
	if !opts.IncludeInjected {
		stripped, injected := referenceStripInjectedText(text)
		text = stripped
		if opts.Tally != nil {
			opts.Tally.Injected += injected
		}
	}

	if !opts.PreserveSystemPrompts {
		stripped, system := referenceStripSystemTags(text)
		text = stripped
		if opts.Tally != nil {
			opts.Tally.System += system
		}
	}

	return text
}

func referenceStripSummaryText(text string, opts parseOptions) string {
	if opts.IncludeInjected && opts.PreserveSystemPrompts {
		return text
	}

	spans := reorienttag.ParseTranscriptSpans(text)
	if len(spans) == 0 {
		return referenceStripUserText(text, opts)
	}

	var pieces []string

	previousEnd := 0

	for _, span := range spans {
		prose := referenceStripUserText(text[previousEnd:span.Start], opts)
		pieces = appendReferencePiece(pieces, strings.TrimSpace(prose))

		var kept []reorienttag.Segment

		for _, segment := range span.Segments {
			if segment.Role == reorienttag.SegmentRoleUser &&
				segment.Kind == reorienttag.SegmentKindChat {
				segment.Text = referenceStripUserText(segment.Text, opts)
				if segment.Text == "" {
					continue
				}
			}

			kept = append(kept, segment)
		}

		pieces = appendReferencePiece(pieces, referenceFramedTranscript(kept))
		previousEnd = span.End
	}

	prose := referenceStripUserText(text[previousEnd:], opts)
	pieces = appendReferencePiece(pieces, strings.TrimSpace(prose))

	return strings.Join(pieces, summaryPieceSeparator)
}

func appendReferencePiece(pieces []string, piece string) []string {
	if piece == "" {
		return pieces
	}

	return append(pieces, piece)
}

func referenceFramedTranscript(segments []reorienttag.Segment) string {
	if len(segments) == 0 {
		return ""
	}

	texts := make([]string, len(segments))
	for index, segment := range segments {
		texts[index] = segment.Text
	}

	boundary := reorienttag.SelectBoundary(texts)

	var body strings.Builder
	body.WriteString(boundary.Header() + "\n")

	for index, segment := range segments {
		if index > 0 {
			body.WriteString("\n\n")
		}

		body.WriteString(
			"<segment role=" + strconv.Quote(string(segment.Role)) +
				" kind=" + strconv.Quote(string(segment.Kind)) + ">\n" + segment.Text +
				"\n</segment:" + strconv.Itoa(int(boundary)) + ">",
		)
	}

	return reorienttag.PreCompactionTranscriptOpen + "\n" + body.String() + "\n" +
		reorienttag.PreCompactionTranscriptClose
}
