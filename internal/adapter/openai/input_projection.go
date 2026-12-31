package openai

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
)

// InputProjection converts input items in order. Only translated routes
// report omissions because native routes can forward the original bytes.
type InputProjection struct {
	Messages  []ChatMessage
	Omissions []InputOmission
	index     int
}

// InputOmission identifies unsupported input without storing its contents.
type InputOmission struct {
	Param    string
	Message  string
	Required bool
}

// Read projects a buffered Responses input array.
//
// Both readers call Append once for each item.
//
// Results:
//   - Messages preserves conversation order.
//   - Omissions identifies input the provider cannot translate.
func (p *InputProjection) Read(raw json.RawMessage) error {
	var items []ResponsesInputMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		slog.Warn("adapter.responses.invalid_input", "err", err)

		return fmt.Errorf("invalid input payload: %w", err)
	}

	for _, item := range items {
		if err := p.Append(item); err != nil {
			return err
		}
	}

	return nil
}

// Append converts one Responses item.
//
// The item index includes controls that do not produce a chat message.
//
// Results:
//   - Messages contains the translated history in input order.
//   - Omissions identifies unsupported items by their original positions.
func (p *InputProjection) Append(item ResponsesInputMessage) error {
	message, include, err := p.project(item)
	if err != nil {
		slog.Warn("adapter.responses.invalid_item", "index", p.index)

		return fmt.Errorf("input[%d]: %w", p.index, err)
	}

	if include {
		p.Messages = append(p.Messages, message)
	}

	p.index++

	return nil
}

func (p *InputProjection) project(item ResponsesInputMessage) (ChatMessage, bool, error) {
	if message, ok, err := item.AgentMessage(); ok {
		if err != nil {
			p.omit("", err.Error(), true)
		}

		return message, err == nil, nil
	}

	if message, ok, err := projectToolMessage(item, p); ok {
		if err != nil {
			return message, false, err
		}

		return message, true, nil
	}

	switch item.Type {
	case ResponsesInputTypeAdditionalTools:
		// The tool catalog consumes these definitions separately.
	case ResponsesInputTypeReasoning:
		// Providers cannot replay foreign signatures without visible text.
		message, ok := item.ReasoningMessage()

		return message, ok, nil
	case ResponsesInputTypeCompaction, "compaction_summary", "context_compaction":
		// The Codex provider restores its own private checkpoints.
	case string(responsesItemWebSearchCall):
		return p.searchHistory(item.ID, item.Action)
	case "", string(responsesItemMessage):
		if role := strings.TrimSpace(item.Role); role != "" {
			content, err := p.normalizeContent(item.Content, "content")
			if err != nil {
				var empty ChatMessage

				return empty, false, err
			}

			var message ChatMessage
			message.Role = role
			message.Content = content

			return message, true, nil
		}

		p.omit("", "message requires a role", false)
	default:
		p.unsupported("", item.Type)
	}

	var empty ChatMessage

	return empty, false, nil
}

func (p *InputProjection) unsupported(path, kind string) {
	message := "unsupported input type"
	if len(kind) > 0 && len(kind) <= 64 && strings.IndexFunc(kind, invalidTypeRune) < 0 {
		message += " " + kind
	}

	p.omit(path, message, false)
}

func invalidTypeRune(r rune) bool {
	return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_'
}

func (p *InputProjection) omit(path, message string, required bool) {
	p.Omissions = append(
		p.Omissions,
		InputOmission{
			Param:    fmt.Sprintf("input[%d]%s", p.index, path),
			Message:  message,
			Required: required,
		},
	)
}

// SearchHistory identifies a previous Responses search for private replay.
type SearchHistory struct {
	ID     string
	Action searchHistoryAction
}

type searchHistoryAction struct {
	Type    string   `json:"type"`
	Query   string   `json:"query,omitempty"`
	Queries []string `json:"queries,omitempty"`
	URL     string   `json:"url,omitempty"`
	Pattern string   `json:"pattern,omitempty"`
}

func (p *InputProjection) searchHistory(
	searchID string,
	raw json.RawMessage,
) (ChatMessage, bool, error) {
	var message ChatMessage
	var action searchHistoryAction
	valid := json.Unmarshal(raw, &action) == nil
	if !valid || action.Type == "" {
		p.unsupported(".action", "web_search_call")

		return message, false, nil
	}

	data, err := json.Marshal(action)
	if err != nil {
		slog.Warn("adapter.responses.search_action_encode_failed", "err", err)

		return message, false, fmt.Errorf("encode web search action: %w", err)
	}

	message.SearchHistory = &SearchHistory{ID: searchID, Action: action}
	message.Role = assistantRole
	message.Content, err = json.Marshal("Previous web search: " + string(data))
	if err != nil {
		slog.Warn("adapter.responses.search_history_encode_failed", "err", err)

		return message, false, fmt.Errorf("encode web search history: %w", err)
	}

	return message, true, nil
}
