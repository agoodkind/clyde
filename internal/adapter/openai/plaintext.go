package openai

import (
	"bytes"
	"encoding/json/v2"
	"strings"

	"goodkind.io/clyde/internal/adapter/content"
)

// Only these fields can represent plain text without losing information.
type plainTextPart struct {
	Type        string                `json:"type"`
	Text        *string               `json:"text"`
	Annotations []ResponsesAnnotation `json:"annotations"`
}

// PlainContentText returns the exact text of a plain OpenAI message.
//
// Each text part contributes its own whitespace. A tool call, annotation,
// or other non-text content requires the original structured message.
// Callers check internal replay data separately.
//
// Example result for adjacent parts containing "a " and "b"
//
//	"a b"
func (message ChatMessage) PlainContentText() (string, bool) {
	switch content.Role(message.Role) {
	case content.RoleUser, content.RoleAssistant, content.RoleDeveloper, content.RoleSystem:
	case content.RoleTool, content.RoleFunction:
		return "", false
	default:
		return "", false
	}

	if message.FunctionCall != nil || len(message.ToolCalls) > 0 || message.ToolCallID != "" ||
		message.Refusal != "" || message.Name != "" || len(message.Annotations) > 0 ||
		message.Reasoning != "" || message.ReasoningContent != "" {
		return "", false
	}

	return plainContentText(bytes.TrimSpace(message.Content))
}

func plainContentText(raw []byte) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}

	if raw[0] == '"' {
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return "", false
		}

		return value, true
	}

	var parts []plainTextPart
	if raw[0] != '[' || json.Unmarshal(raw, &parts, json.RejectUnknownMembers(true)) != nil ||
		len(parts) == 0 {
		return "", false
	}

	var text strings.Builder

	for _, part := range parts {
		if part.Text == nil || len(part.Annotations) != 0 || part.Type == "" ||
			canonicalContentPartType(part.Type) != string(openAIChatContentPartText) {
			return "", false
		}

		text.WriteString(*part.Text)
	}

	return text.String(), true
}
