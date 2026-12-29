package codex

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/config"
)

var errSavedReasoning = errors.New("invalid saved Codex history")

// Preserve the original Responses item for later continuations. Only the
// Codex encoder reads the native reasoning fields.
type savedItem struct {
	openai.ResponsesInputMessage

	ID        string `json:"id"`
	Encrypted string `json:"encrypted_content"`
}

type savedOutput struct {
	Items []json.RawMessage `json:"output"`
}

// RestoreResponseHistory restores native reasoning in its original order.
//
// Keep file substitutions from the current request and use the existing
// Codex encoding policy for reasoning summaries and encrypted content.
//
// Results:
//   - input: complete input to save if the next turn succeeds.
//   - error: malformed history or an inconsistent message count.
func (p *Provider) RestoreResponseHistory(
	request *resolver.ResolvedRequest,
	input json.RawMessage,
	output json.RawMessage,
) (json.RawMessage, error) {
	if p.cfg.Reasoning.ResolvedRoundTripEncrypted() == config.CodexRoundTripEncryptedDrop {
		return nil, nil
	}

	marker := []byte(`"encrypted_content"`)
	if !bytes.Contains(input, marker) && !bytes.Contains(output, marker) {
		return nil, nil
	}

	var prior []json.RawMessage
	var response savedOutput
	var current []json.RawMessage
	if json.Unmarshal(input, &prior) != nil || json.Unmarshal(output, &response) != nil ||
		json.Unmarshal(request.Responses.Input, &current) != nil {
		return nil, errSavedReasoning
	}

	var history savedHistory
	history.messages = request.OpenAI.Messages
	instructions := request.Responses.Instructions
	if instructions != nil && strings.TrimSpace(*instructions) != "" {
		history.position++
	}

	for _, raw := range append(prior, response.Items...) {
		if err := history.add(raw); err != nil {
			return nil, err
		}
	}

	if len(history.result) == 0 {
		return nil, nil
	}

	if history.portable > len(current) {
		return nil, errSavedReasoning
	}

	restored, err := json.Marshal(append(history.items, current[history.portable:]...))
	if err != nil {
		return nil, errSavedReasoning
	}

	request.OpenAI.Input = nil
	history.result = append(history.result, history.messages[history.offset:]...)
	request.OpenAI.Messages = history.result

	return restored, nil
}

type savedHistory struct {
	messages []openai.ChatMessage
	result   []openai.ChatMessage
	items    []json.RawMessage
	portable int
	position int
	offset   int
}

func (history *savedHistory) add(raw json.RawMessage) error {
	var item savedItem
	if json.Unmarshal(raw, &item) != nil {
		return errSavedReasoning
	}

	if item.Type == openai.ResponsesInputTypeCompaction {
		return nil
	}

	if item.Type != openai.ResponsesInputTypeReasoning {
		history.portable++
		history.items = append(history.items, raw)
		if item.projectsMessage() {
			history.position++
		}

		return nil
	}

	if item.ID == "" || item.Encrypted == "" {
		return nil
	}

	if history.position > len(history.messages) {
		return errSavedReasoning
	}

	var message openai.ChatMessage
	message.Role = string(codexChatRoleAssistant)
	message.ReplayParts = item.replayParts()
	history.result = append(history.result, history.messages[history.offset:history.position]...)
	history.result = append(history.result, message)
	history.offset = history.position
	history.items = append(history.items, raw)

	return nil
}

// Agent messages and searches count even without a role or call ID.
func (item *savedItem) projectsMessage() bool {
	switch item.Type {
	case openai.ResponsesInputTypeAdditionalTools:
		return false
	case openai.ResponsesInputTypeAgentMessage, "web_search_call", "function_call_output",
		openai.ResponsesInputTypeCustomToolCallOutput:
		return true
	default:
		return item.Role != "" || item.CallID != ""
	}
}

func (item *savedItem) replayParts() []render.SyntheticPart {
	summary, _ := item.ReasoningMessage()
	var part render.SyntheticPart
	part.Kind = render.SyntheticReasoning
	part.Origin = render.OriginCodex
	part.Ref = item.ID
	part.Encrypted = item.Encrypted
	part.Body = summary.Reasoning

	return []render.SyntheticPart{part}
}
