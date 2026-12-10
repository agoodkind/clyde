package geministore

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"goodkind.io/clyde/internal/transcript"
)

type brainStepType string

const (
	brainStepUserInput       brainStepType = "USER_INPUT"
	brainStepPlannerResponse brainStepType = "PLANNER_RESPONSE"
	brainStepGeneric         brainStepType = "GENERIC"
	brainStepCheckpoint      brainStepType = "CHECKPOINT"
	brainStepSystemMessage   brainStepType = "SYSTEM_MESSAGE"
)

const (
	brainHeaderLineCap = 64
	maxPromptParts     = 3
)

// BrainTranscriptToolCall stores one tool call from transcript_full.jsonl or
// overview.txt.
type BrainTranscriptToolCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// BrainTranscriptLine stores one line of Antigravity transcript_full.jsonl or
// overview.txt.
type BrainTranscriptLine struct {
	StepIndex       int                       `json:"step_index"`
	Source          string                    `json:"source"`
	Type            string                    `json:"type"`
	Status          string                    `json:"status"`
	CreatedAt       string                    `json:"created_at"`
	Model           string                    `json:"model"`
	InputTokens     int                       `json:"input_tokens"`
	CacheReadTokens int                       `json:"cache_read_tokens"`
	OutputTokens    int                       `json:"output_tokens"`
	Content         string                    `json:"content"`
	Thinking        string                    `json:"thinking"`
	Error           string                    `json:"error"`
	ToolCalls       []BrainTranscriptToolCall `json:"tool_calls"`
}

// TranscriptHeader holds metadata scanned from the top lines of
// transcript_full.jsonl or overview.txt.
type TranscriptHeader struct {
	FirstUserPrompt string
	Model           string
	CreatedAt       time.Time
}

// SubagentDescriptor stores metadata from
// .system_generated/subagents/<child-uuid>.json.
type SubagentDescriptor struct {
	ConversationID string `json:"conversationId"`
	Descriptor     struct {
		TypeName string `json:"typeName"`
		Role     string `json:"role"`
	} `json:"subagentDescriptor"`
	WorkspaceURIs []string `json:"workspaceUris"`
}

// ReadBrainTranscriptHeader scans only the opening lines of
// transcript_full.jsonl or overview.txt to extract created time, first user
// prompt, and model.
//
// Stopping early avoids reading large tool outputs when building lightweight
// discovery records.
//
//	header, err := ReadBrainTranscriptHeader(path)
//	if err != nil {
//		return err
//	}
//	fmt.Println(header.Model, header.FirstUserPrompt)
func ReadBrainTranscriptHeader(path string) (TranscriptHeader, error) {
	header := TranscriptHeader{
		FirstUserPrompt: "",
		Model:           "",
		CreatedAt:       time.Time{},
	}

	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		slog.Warn(
			"providers.gemini.store.brain_transcript_open_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return header, fmt.Errorf("open brain transcript %s: %w", path, err)
	}

	defer func() { _ = file.Close() }()

	reader := bufio.NewReader(file)

	for range brainHeaderLineCap {
		raw, readErr := reader.ReadBytes('\n')
		line := bytes.TrimSpace(raw)
		if len(line) > 0 && applyBrainHeaderLine(line, &header) {
			break
		}

		if readErr == io.EOF {
			break
		}

		if readErr != nil {
			slog.Warn(
				"providers.gemini.store.brain_transcript_header_read_failed",
				"concern",
				concern,
				"path",
				path,
				"err",
				readErr,
			)

			return header, fmt.Errorf("read brain transcript header %s: %w", path, readErr)
		}
	}

	return header, nil
}

func applyBrainHeaderLine(line []byte, header *TranscriptHeader) bool {
	var parsed BrainTranscriptLine
	if json.Unmarshal(line, &parsed) != nil {
		return false
	}

	if header.CreatedAt.IsZero() {
		header.CreatedAt = parseRFC3339OrZero(parsed.CreatedAt)
	}

	if header.FirstUserPrompt == "" && brainStepType(parsed.Type) == brainStepUserInput {
		header.FirstUserPrompt = SplitUserPromptContent(parsed.Content, false, nil)
	}

	if header.Model == "" && strings.TrimSpace(parsed.Model) != "" {
		header.Model = strings.TrimSpace(parsed.Model)
	}

	return !header.CreatedAt.IsZero() && header.FirstUserPrompt != "" && header.Model != ""
}

// StreamBrainTranscript streams normalized messages from transcript_full.jsonl,
// transcript.jsonl, or legacy overview.txt.
//
// Antigravity writes one JSON object per step into its brain logs, and this
// stream converts user inputs, assistant responses, tool outputs, checkpoints,
// and system messages into Clyde transcript messages.
//
//	for msg, err := range StreamBrainTranscript(path, brainDir, opts) {
//		if err != nil {
//			return err
//		}
//		fmt.Println(msg.Role, msg.Content)
//	}
func StreamBrainTranscript(
	path string,
	brainDir string,
	opts LoadOptions,
) iter.Seq2[transcript.Message, error] {
	return func(yield func(transcript.Message, error) bool) {
		messages, err := readBrainTranscriptMessages(path, brainDir, opts)
		if err != nil {
			yield(emptyTranscriptMessage(), err)

			return
		}

		for _, msg := range messages {
			if !yield(msg, nil) {
				return
			}
		}
	}
}

func readBrainTranscriptMessages(
	path string,
	brainDir string,
	opts LoadOptions,
) ([]transcript.Message, error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		slog.Warn(
			"providers.gemini.store.brain_transcript_open_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return nil, fmt.Errorf("open brain transcript %s: %w", path, err)
	}

	defer func() { _ = file.Close() }()

	messages := make([]transcript.Message, 0)
	reader := bufio.NewReader(file)

	for {
		raw, readErr := reader.ReadBytes('\n')
		line := bytes.TrimSpace(raw)
		if len(line) > 0 {
			var entry BrainTranscriptLine
			if json.Unmarshal(line, &entry) == nil {
				applyBrainTranscriptLine(&messages, entry, brainDir, opts)
			}
		}

		if readErr == io.EOF {
			return messages, nil
		}

		if readErr != nil {
			slog.Warn(
				"providers.gemini.store.brain_transcript_read_failed",
				"concern",
				concern,
				"path",
				path,
				"err",
				readErr,
			)

			return messages, fmt.Errorf("read brain transcript %s: %w", path, readErr)
		}
	}
}

func applyBrainTranscriptLine(
	messages *[]transcript.Message,
	entry BrainTranscriptLine,
	brainDir string,
	opts LoadOptions,
) {
	defer transcript.ContainMappingPanic()

	createdAt := parseRFC3339OrZero(entry.CreatedAt)
	stepUUID := fmt.Sprintf("step-%d", entry.StepIndex)

	switch brainStepType(entry.Type) {
	case brainStepUserInput:
		appendBrainUserInput(messages, stepUUID, createdAt, entry, opts)
	case brainStepPlannerResponse:
		appendBrainPlannerResponse(messages, stepUUID, createdAt, entry)
	case brainStepGeneric:
		applyBrainGenericToolOutput(*messages, entry, brainDir, opts)
	case brainStepCheckpoint:
		appendBrainCheckpoint(messages, stepUUID, createdAt, entry)
	case brainStepSystemMessage:
		appendBrainSystemMessage(messages, stepUUID, createdAt, entry, opts)
	}
}

func appendBrainUserInput(
	messages *[]transcript.Message,
	stepUUID string,
	createdAt time.Time,
	entry BrainTranscriptLine,
	opts LoadOptions,
) {
	text := SplitUserPromptContent(entry.Content, opts.IncludeInjected, opts.HarnessTally)
	if text == "" {
		return
	}

	*messages = append(
		*messages,
		newTranscriptMessage(
			stepUUID,
			"user",
			transcript.MessageVisibilityVisible,
			createdAt,
			text,
			"",
			nil,
			nil,
		),
	)
}

func appendBrainPlannerResponse(
	messages *[]transcript.Message,
	stepUUID string,
	createdAt time.Time,
	entry BrainTranscriptLine,
) {
	tools := buildJSONLToolCalls(entry.ToolCalls, entry.StepIndex, createdAt)
	text := strings.TrimSpace(entry.Content)
	thinking := strings.TrimSpace(entry.Thinking)
	if text == "" && thinking == "" && len(tools) == 0 {
		return
	}

	*messages = append(
		*messages,
		newTranscriptMessage(
			stepUUID,
			"assistant",
			transcript.MessageVisibilityVisible,
			createdAt,
			text,
			thinking,
			tools,
			nil,
		),
	)
}

func applyBrainGenericToolOutput(
	messages []transcript.Message,
	entry BrainTranscriptLine,
	brainDir string,
	opts LoadOptions,
) {
	if !opts.IncludeToolOutputs {
		return
	}

	output := resolveToolOutputText(brainDir, entry.StepIndex, "", "", entry, true)
	isError := entry.Status == "ERROR" || strings.TrimSpace(entry.Error) != ""
	attachToolOutputFallback(messages, output, isError)
}

func appendBrainCheckpoint(
	messages *[]transcript.Message,
	stepUUID string,
	createdAt time.Time,
	entry BrainTranscriptLine,
) {
	summary := strings.TrimSpace(entry.Content)
	if summary == "" {
		return
	}

	compaction := &transcript.CompactionMetadata{
		Kind:                      transcript.CompactionKindSummary,
		Trigger:                   transcript.CompactionTriggerAuto,
		PreTokens:                 entry.InputTokens + entry.CacheReadTokens,
		PostTokens:                entry.OutputTokens,
		TokensSaved:               0,
		MessagesSummarized:        0,
		ReplacementHistoryCount:   0,
		HeadUUID:                  "",
		AnchorUUID:                "",
		TailUUID:                  "",
		ContextItems:              nil,
		UserContext:               "",
		Direction:                 "",
		PreCompactDiscoveredTools: nil,
		CompactedToolIDs:          nil,
		ClearedAttachmentUUIDs:    nil,
		RawCompactMetadata:        nil,
		RawMicrocompactMetadata:   nil,
		RawSummarizeMetadata:      nil,
	}
	*messages = append(
		*messages,
		newTranscriptMessage(
			stepUUID,
			"user",
			transcript.MessageVisibilityTranscriptOnly,
			createdAt,
			summary,
			"",
			nil,
			compaction,
		),
	)
}

func appendBrainSystemMessage(
	messages *[]transcript.Message,
	stepUUID string,
	createdAt time.Time,
	entry BrainTranscriptLine,
	opts LoadOptions,
) {
	if !opts.IncludeSystemMessages {
		if opts.HarnessTally != nil {
			opts.HarnessTally.System++
		}

		return
	}

	text := strings.TrimSpace(entry.Content)
	if text == "" {
		return
	}

	*messages = append(
		*messages,
		newTranscriptMessage(
			stepUUID,
			"system",
			transcript.MessageVisibilityTranscriptOnly,
			createdAt,
			text,
			"",
			nil,
			nil,
		),
	)
}

func buildJSONLToolCalls(
	calls []BrainTranscriptToolCall,
	stepIndex int,
	timestamp time.Time,
) []transcript.ToolCall {
	if len(calls) == 0 {
		return nil
	}

	out := make([]transcript.ToolCall, 0, len(calls))
	for callIdx, call := range calls {
		input := transcript.ToolInputJSON{Raw: call.Args}
		display, lang := ToolDisplayText(call.Name, input)
		var callTime *time.Time
		if !timestamp.IsZero() {
			copyTime := timestamp
			callTime = &copyTime
		}

		out = append(
			out,
			transcript.ToolCall{
				ID:               fmt.Sprintf("step-%d-call-%d", stepIndex, callIdx),
				Name:             call.Name,
				Input:            input,
				Display:          display,
				DisplayLang:      lang,
				Output:           "",
				IsError:          false,
				Attachments:      nil,
				Timestamp:        callTime,
				TimestampUnknown: callTime == nil,
			},
		)
	}

	return out
}

func loadCompanionTranscriptSteps(brainDir string) map[int]BrainTranscriptLine {
	if brainDir == "" {
		return nil
	}

	candidates := []string{
		filepath.Join(brainDir, ".system_generated", "logs", "transcript_full.jsonl"),
		filepath.Join(brainDir, ".system_generated", "logs", "transcript.jsonl"),
	}

	var path string

	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			path = candidate

			break
		}
	}

	if path == "" {
		return nil
	}

	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil
	}

	defer func() { _ = file.Close() }()

	steps := make(map[int]BrainTranscriptLine)
	reader := bufio.NewReader(file)

	for {
		raw, readErr := reader.ReadBytes('\n')
		line := bytes.TrimSpace(raw)
		if len(line) > 0 {
			var parsed BrainTranscriptLine
			if json.Unmarshal(line, &parsed) == nil {
				steps[parsed.StepIndex] = parsed
			}
		}

		if readErr != nil {
			return steps
		}
	}
}

// SplitUserPromptContent unwraps Antigravity <USER_REQUEST> blocks and removes
// trailing <ADDITIONAL_METADATA> and <USER_SETTINGS_CHANGE> harness wrappers
// when includeInjected is false.
//
// Quoted tags inside the user request stay intact because the parser prefers
// the closing tag followed by harness metadata or the end of the prompt.
//
//	clean := SplitUserPromptContent("<USER_REQUEST>hello</USER_REQUEST>", false, tally)
//	fmt.Println(clean) // hello
func SplitUserPromptContent(
	raw string,
	includeInjected bool,
	tally *transcript.HarnessStrips,
) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || includeInjected {
		return trimmed
	}

	const openTag = "<USER_REQUEST>"
	const closeTag = "</USER_REQUEST>"

	leadingRaw, afterOpen, found := strings.Cut(trimmed, openTag)
	if !found {
		stripped, removed := stripTrailingHarnessBlocks(trimmed)
		if removed && tally != nil {
			tally.Injected++
		}

		return stripped
	}

	leading := strings.TrimSpace(leadingRaw)
	closeIdx := findOuterUserRequestClose(afterOpen)
	if closeIdx < 0 {
		return trimmed
	}

	requestBody := strings.TrimSpace(afterOpen[:closeIdx])
	trailing := strings.TrimSpace(afterOpen[closeIdx+len(closeTag):])
	remainingTrailing, removed := stripTrailingHarnessBlocks(trailing)
	if removed && tally != nil {
		tally.Injected++
	}

	parts := make([]string, 0, maxPromptParts)
	if leading != "" {
		parts = append(parts, leading)
	}

	if requestBody != "" {
		parts = append(parts, requestBody)
	}

	if remainingTrailing != "" {
		parts = append(parts, remainingTrailing)
	}

	return strings.TrimSpace(strings.Join(parts, "\n\n"))
}

// findOuterUserRequestClose locates the </USER_REQUEST> marker that terminates
// Antigravity's outer wrapper, preferring a marker immediately followed by
// harness metadata tags or the end of the string so quoted tags inside user
// text stay untouched.
func findOuterUserRequestClose(afterOpen string) int {
	const closeTag = "</USER_REQUEST>"
	lastIdx := -1
	searchStart := 0

	for {
		rel := strings.Index(afterOpen[searchStart:], closeTag)
		if rel < 0 {
			return lastIdx
		}

		idx := searchStart + rel
		afterClose := strings.TrimSpace(afterOpen[idx+len(closeTag):])
		if afterClose == "" ||
			strings.HasPrefix(afterClose, "<ADDITIONAL_METADATA>") ||
			strings.HasPrefix(afterClose, "<USER_SETTINGS_CHANGE>") {
			lastIdx = idx
		} else if lastIdx < 0 {
			lastIdx = idx
		}

		searchStart = idx + len(closeTag)
	}
}

func stripTrailingHarnessBlocks(text string) (string, bool) {
	remaining := strings.TrimSpace(text)
	removed := false
	tags := []string{"ADDITIONAL_METADATA", "USER_SETTINGS_CHANGE"}

	for {
		matched := false

		for _, tag := range tags {
			openTag := "<" + tag + ">"
			closeTag := "</" + tag + ">"
			if !strings.HasPrefix(remaining, openTag) {
				continue
			}

			closeIdx := strings.Index(remaining, closeTag)
			if closeIdx < 0 {
				continue
			}

			remaining = strings.TrimSpace(remaining[closeIdx+len(closeTag):])
			removed = true
			matched = true
		}

		if !matched {
			return remaining, removed
		}
	}
}

// ReadSubagentDescriptors reads .system_generated/subagents/*.json files under
// one parent brain directory.
//
// Missing subagent directories return a nil slice without error so discovery
// treats conversations without spawned subagents cleanly.
//
//	children, err := ReadSubagentDescriptors(brainDir)
//	if err != nil {
//		return err
//	}
//	fmt.Println(len(children))
func ReadSubagentDescriptors(brainDir string) ([]SubagentDescriptor, error) {
	subagentsDir := filepath.Join(brainDir, ".system_generated", "subagents")
	entries, err := os.ReadDir(subagentsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}

		slog.Warn(
			"providers.gemini.store.subagent_dir_read_failed",
			"concern",
			concern,
			"path",
			subagentsDir,
			"err",
			err,
		)

		return nil, fmt.Errorf("read subagent descriptors %s: %w", subagentsDir, err)
	}

	out := make([]SubagentDescriptor, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}

		data, readErr := os.ReadFile(filepath.Join(subagentsDir, entry.Name()))
		if readErr != nil {
			continue
		}

		var desc SubagentDescriptor
		if json.Unmarshal(data, &desc) == nil && strings.TrimSpace(desc.ConversationID) != "" {
			out = append(out, desc)
		}
	}

	return out, nil
}

func parseRFC3339OrZero(raw string) time.Time {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}
	}

	if parsed, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return parsed.UTC()
	}

	if parsed, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return parsed.UTC()
	}

	return time.Time{}
}

func emptyTranscriptMessage() transcript.Message {
	return transcript.Message{
		UUID:              "",
		ParentUUID:        "",
		LogicalParentUUID: "",
		Role:              "",
		Visibility:        "",
		Compaction:        nil,
		Timestamp:         time.Time{},
		Text:              "",
		Thinking:          "",
		HasTools:          false,
		Tools:             nil,
		Attachments:       nil,
		TextParts:         nil,
	}
}
