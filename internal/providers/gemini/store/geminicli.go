package geministore

import (
	"bufio"
	"bytes"
	"encoding/json"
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

type cliMessageType string

const (
	cliMessageTypeUser      cliMessageType = "user"
	cliMessageTypeGemini    cliMessageType = "gemini"
	cliMessageTypeAssistant cliMessageType = "assistant"
	cliMessageTypeModel     cliMessageType = "model"
	cliMessageTypeInfo      cliMessageType = "info"
	cliMessageTypeWarning   cliMessageType = "warning"
	cliMessageTypeError     cliMessageType = "error"
)

// CLISessionHeader stores record-shaping metadata from one standalone
// @google/gemini-cli session JSON or JSONL file.
type CLISessionHeader struct {
	SessionID       string
	WorkspaceRoot   string
	Model           string
	FirstUserPrompt string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type cliSessionMetaLine struct {
	SessionID   string          `json:"sessionId"`
	StartTime   string          `json:"startTime"`
	LastUpdated string          `json:"lastUpdated"`
	Kind        string          `json:"kind"`
	Messages    []cliMessageRaw `json:"messages"`
}

type cliSetUpdateLine struct {
	Set struct {
		LastUpdated string `json:"lastUpdated"`
	} `json:"$set"`
}

type cliThought struct {
	Subject     string `json:"subject"`
	Description string `json:"description"`
	Timestamp   string `json:"timestamp"`
}

type cliToolCall struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Args        json.RawMessage `json:"args"`
	Status      string          `json:"status"`
	Timestamp   string          `json:"timestamp"`
	Description string          `json:"description"`
	Result      json.RawMessage `json:"result"`
}

type cliToolResultItem struct {
	FunctionResponse *cliFunctionResponse `json:"functionResponse"`
}

type cliFunctionResponse struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Response struct {
		Output json.RawMessage `json:"output"`
		Error  string          `json:"error"`
	} `json:"response"`
}

type cliMessageRaw struct {
	ID        string          `json:"id"`
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Content   json.RawMessage `json:"content"`
	Thoughts  []cliThought    `json:"thoughts"`
	Model     string          `json:"model"`
	ToolCalls []cliToolCall   `json:"toolCalls"`
}

type cliTextPart struct {
	Text string `json:"text"`
}

// ReadGeminiCLISessionHeader reads header metadata and sibling .project_root
// from one ~/.gemini/tmp/<project>/chats/session-*.{jsonl,json} file.
//
// JSONL files scan only the opening lines to avoid loading full tool outputs
// during discovery, while legacy JSON files unmarshal the session envelope.
//
//	header, err := ReadGeminiCLISessionHeader(path)
//	if err != nil {
//		return err
//	}
//	fmt.Println(header.SessionID, header.Model)
func ReadGeminiCLISessionHeader(path string) (CLISessionHeader, error) {
	header := CLISessionHeader{
		SessionID:       "",
		WorkspaceRoot:   readProjectRootForChat(path),
		Model:           "",
		FirstUserPrompt: "",
		CreatedAt:       time.Time{},
		UpdatedAt:       time.Time{},
	}

	if strings.HasSuffix(path, ".json") {
		return readGeminiCLIJSONHeader(path, header)
	}

	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		slog.Warn(
			"providers.gemini.store.cli_session_open_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return header, fmt.Errorf("open gemini-cli session %s: %w", path, err)
	}

	defer func() { _ = file.Close() }()

	reader := bufio.NewReader(file)

	for range brainHeaderLineCap {
		raw, readErr := reader.ReadBytes('\n')
		line := bytes.TrimSpace(raw)
		if len(line) > 0 && applyCLISessionHeaderLine(line, &header) {
			break
		}

		if readErr == io.EOF {
			break
		}

		if readErr != nil {
			slog.Warn(
				"providers.gemini.store.cli_session_header_read_failed",
				"concern",
				concern,
				"path",
				path,
				"err",
				readErr,
			)

			return header, fmt.Errorf("read gemini-cli session header %s: %w", path, readErr)
		}
	}

	return header, nil
}

func applyCLISessionHeaderLine(line []byte, header *CLISessionHeader) bool {
	if header.SessionID == "" {
		var meta cliSessionMetaLine
		if json.Unmarshal(line, &meta) == nil && meta.SessionID != "" {
			header.SessionID = strings.TrimSpace(meta.SessionID)
			header.CreatedAt = parseRFC3339OrZero(meta.StartTime)
			header.UpdatedAt = parseRFC3339OrZero(meta.LastUpdated)

			return false
		}
	}

	var msg cliMessageRaw
	if json.Unmarshal(line, &msg) == nil && msg.Type != "" {
		if header.FirstUserPrompt == "" && cliMessageType(msg.Type) == cliMessageTypeUser {
			header.FirstUserPrompt = extractCLIContentText(msg.Content)
		}

		if header.Model == "" && strings.TrimSpace(msg.Model) != "" {
			header.Model = strings.TrimSpace(msg.Model)
		}
	}

	return header.SessionID != "" && header.FirstUserPrompt != "" && header.Model != ""
}

func readGeminiCLIJSONHeader(path string, header CLISessionHeader) (CLISessionHeader, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		slog.Warn(
			"providers.gemini.store.cli_json_header_read_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return header, fmt.Errorf("read gemini-cli json session %s: %w", path, err)
	}

	var doc cliSessionMetaLine
	if err := json.Unmarshal(data, &doc); err != nil {
		slog.Warn(
			"providers.gemini.store.cli_json_header_decode_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return header, fmt.Errorf("decode gemini-cli json session %s: %w", path, err)
	}

	header.SessionID = strings.TrimSpace(doc.SessionID)
	header.CreatedAt = parseRFC3339OrZero(doc.StartTime)
	header.UpdatedAt = parseRFC3339OrZero(doc.LastUpdated)

	for _, msg := range doc.Messages {
		if header.FirstUserPrompt == "" && cliMessageType(msg.Type) == cliMessageTypeUser {
			header.FirstUserPrompt = extractCLIContentText(msg.Content)
		}

		if header.Model == "" && strings.TrimSpace(msg.Model) != "" {
			header.Model = strings.TrimSpace(msg.Model)
		}
	}

	return header, nil
}

// StreamGeminiCLISession streams normalized transcript messages from one
// standalone @google/gemini-cli .jsonl or .json session file.
//
// Repeated message IDs in .jsonl replace earlier drafts in place so completed
// toolCalls stay attached to the final message without duplicating turns.
//
//	for msg, err := range StreamGeminiCLISession(path, opts) {
//		if err != nil {
//			return err
//		}
//		fmt.Println(msg.Role, msg.Content)
//	}
func StreamGeminiCLISession(
	path string,
	opts LoadOptions,
) iter.Seq2[transcript.Message, error] {
	return func(yield func(transcript.Message, error) bool) {
		rawMessages, err := loadGeminiCLIRawMessages(path)
		if err != nil {
			yield(emptyTranscriptMessage(), err)

			return
		}

		for _, rawMsg := range rawMessages {
			msg, ok := convertCLIMessage(rawMsg, opts)
			if !ok {
				continue
			}

			if !yield(msg, nil) {
				return
			}
		}
	}
}

func loadGeminiCLIRawMessages(path string) ([]cliMessageRaw, error) {
	if strings.HasSuffix(path, ".json") {
		return loadGeminiCLIJSONMessages(path)
	}

	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		slog.Warn(
			"providers.gemini.store.cli_session_open_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return nil, fmt.Errorf("open gemini-cli session %s: %w", path, err)
	}

	defer func() { _ = file.Close() }()

	ordered := make([]cliMessageRaw, 0)
	indexByID := make(map[string]int)
	reader := bufio.NewReader(file)

	for {
		raw, readErr := reader.ReadBytes('\n')
		line := bytes.TrimSpace(raw)
		if len(line) > 0 {
			ordered = appendCLIRawLine(line, ordered, indexByID)
		}

		if readErr == io.EOF {
			return ordered, nil
		}

		if readErr != nil {
			slog.Warn(
				"providers.gemini.store.cli_session_read_failed",
				"concern",
				concern,
				"path",
				path,
				"err",
				readErr,
			)

			return ordered, fmt.Errorf("read gemini-cli session %s: %w", path, readErr)
		}
	}
}

func loadGeminiCLIJSONMessages(path string) ([]cliMessageRaw, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		slog.Warn(
			"providers.gemini.store.cli_json_read_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return nil, fmt.Errorf("read gemini-cli json session %s: %w", path, err)
	}

	var doc cliSessionMetaLine
	if err := json.Unmarshal(data, &doc); err != nil {
		slog.Warn(
			"providers.gemini.store.cli_json_decode_failed",
			"concern",
			concern,
			"path",
			path,
			"err",
			err,
		)

		return nil, fmt.Errorf("decode gemini-cli json session %s: %w", path, err)
	}

	return doc.Messages, nil
}

func appendCLIRawLine(
	line []byte,
	ordered []cliMessageRaw,
	indexByID map[string]int,
) []cliMessageRaw {
	var setUpdate cliSetUpdateLine
	if json.Unmarshal(line, &setUpdate) == nil && setUpdate.Set.LastUpdated != "" {
		return ordered
	}

	var msg cliMessageRaw
	if json.Unmarshal(line, &msg) != nil || msg.Type == "" {
		return ordered
	}

	if msg.ID == "" {
		return append(ordered, msg)
	}

	if existingIdx, found := indexByID[msg.ID]; found {
		ordered[existingIdx] = msg

		return ordered
	}

	indexByID[msg.ID] = len(ordered)

	return append(ordered, msg)
}

func convertCLIMessage(
	raw cliMessageRaw,
	opts LoadOptions,
) (transcript.Message, bool) {
	defer transcript.ContainMappingPanic()

	createdAt := parseRFC3339OrZero(raw.Timestamp)
	text := extractCLIContentText(raw.Content)

	switch cliMessageType(raw.Type) {
	case cliMessageTypeUser:
		if text == "" {
			return emptyTranscriptMessage(), false
		}

		return newTranscriptMessage(
			raw.ID,
			string(cliMessageTypeUser),
			transcript.MessageVisibilityVisible,
			createdAt,
			text,
			"",
			nil,
			nil,
		), true

	case cliMessageTypeGemini, cliMessageTypeAssistant, cliMessageTypeModel:
		thinking := formatCLIThoughts(raw.Thoughts)
		tools := buildCLIToolCalls(raw.ToolCalls, opts.IncludeToolOutputs)
		if text == "" && thinking == "" && len(tools) == 0 {
			return emptyTranscriptMessage(), false
		}

		return newTranscriptMessage(
			raw.ID,
			string(cliMessageTypeAssistant),
			transcript.MessageVisibilityVisible,
			createdAt,
			text,
			thinking,
			tools,
			nil,
		), true

	case cliMessageTypeInfo, cliMessageTypeWarning, cliMessageTypeError:
		if !opts.IncludeSystemMessages {
			if opts.HarnessTally != nil {
				opts.HarnessTally.System++
			}

			return emptyTranscriptMessage(), false
		}

		if text == "" {
			return emptyTranscriptMessage(), false
		}

		return newTranscriptMessage(
			raw.ID,
			"system",
			transcript.MessageVisibilityTranscriptOnly,
			createdAt,
			text,
			"",
			nil,
			nil,
		), true

	default:
		return emptyTranscriptMessage(), false
	}
}

func extractCLIContentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}

	if trimmed[0] == '"' {
		var text string
		if json.Unmarshal(trimmed, &text) == nil {
			return strings.TrimSpace(text)
		}

		return ""
	}

	if trimmed[0] == '[' {
		var parts []cliTextPart
		if json.Unmarshal(trimmed, &parts) != nil {
			return ""
		}

		chunks := make([]string, 0, len(parts))
		for _, part := range parts {
			if piece := strings.TrimSpace(part.Text); piece != "" {
				chunks = append(chunks, piece)
			}
		}

		return strings.TrimSpace(strings.Join(chunks, "\n"))
	}

	return ""
}

func formatCLIThoughts(thoughts []cliThought) string {
	if len(thoughts) == 0 {
		return ""
	}

	blocks := make([]string, 0, len(thoughts))
	for _, thought := range thoughts {
		subject := strings.TrimSpace(thought.Subject)
		desc := strings.TrimSpace(thought.Description)
		switch {
		case subject != "" && desc != "":
			blocks = append(blocks, subject+": "+desc)
		case desc != "":
			blocks = append(blocks, desc)
		case subject != "":
			blocks = append(blocks, subject)
		}
	}

	return strings.TrimSpace(strings.Join(blocks, "\n\n"))
}

func buildCLIToolCalls(calls []cliToolCall, includeOutputs bool) []transcript.ToolCall {
	if len(calls) == 0 {
		return nil
	}

	out := make([]transcript.ToolCall, 0, len(calls))
	for _, call := range calls {
		input := transcript.ToolInputJSON{Raw: call.Args}
		display, lang := ToolDisplayText(call.Name, input)
		output := ""
		isError := call.Status != "" && call.Status != "success"

		if includeOutputs {
			output, isError = extractCLIToolOutput(call.Result, isError)
		}

		var timestamp *time.Time
		if parsed := parseRFC3339OrZero(call.Timestamp); !parsed.IsZero() {
			timestamp = &parsed
		}

		out = append(
			out,
			transcript.ToolCall{
				ID:               call.ID,
				Name:             call.Name,
				Input:            input,
				Display:          display,
				DisplayLang:      lang,
				Output:           output,
				IsError:          isError,
				Attachments:      nil,
				Timestamp:        timestamp,
				TimestampUnknown: timestamp == nil,
			},
		)
	}

	return out
}

func extractCLIToolOutput(rawResult json.RawMessage, defaultIsError bool) (string, bool) {
	trimmed := bytes.TrimSpace(rawResult)
	if len(trimmed) == 0 {
		return "", defaultIsError
	}

	if trimmed[0] == '"' {
		var text string
		if json.Unmarshal(trimmed, &text) == nil {
			return strings.TrimSpace(text), defaultIsError
		}
	}

	var results []cliToolResultItem
	if json.Unmarshal(trimmed, &results) != nil {
		return string(trimmed), defaultIsError
	}

	isError := defaultIsError
	parts := make([]string, 0, len(results))

	for _, item := range results {
		if item.FunctionResponse == nil {
			continue
		}

		if errText := strings.TrimSpace(item.FunctionResponse.Response.Error); errText != "" {
			parts = append(parts, errText)
			isError = true
		}

		outText := decodeRawJSONStringOrText(item.FunctionResponse.Response.Output)
		if outText != "" {
			parts = append(parts, outText)
		}
	}

	return strings.TrimSpace(strings.Join(parts, "\n")), isError
}

func decodeRawJSONStringOrText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}

	if trimmed[0] == '"' {
		var text string
		if json.Unmarshal(trimmed, &text) == nil {
			return strings.TrimSpace(text)
		}
	}

	return string(trimmed)
}

func readProjectRootForChat(chatPath string) string {
	projectDir := filepath.Dir(filepath.Dir(filepath.Clean(chatPath)))
	data, err := os.ReadFile(filepath.Join(projectDir, ".project_root"))
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(data))
}
