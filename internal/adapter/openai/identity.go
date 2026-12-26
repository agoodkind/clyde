package openai

import (
	"encoding/json"
	"strings"
)

// MetadataValues isolates the arbitrary values clients send in Chat metadata.
type MetadataValues map[string]json.RawMessage

// MetadataValues decodes the client metadata on this request.
//
// Invalid metadata cannot establish an identity.
//
// Results:
//   - values: metadata entries or nil when the request omits a valid object.
func (req ChatRequest) MetadataValues() MetadataValues {
	var values MetadataValues
	if len(req.Metadata) == 0 || json.Unmarshal(req.Metadata, &values) != nil {
		return nil
	}

	return values
}

// FirstString returns the first nonempty string in the given key order.
//
// Clients may use several spellings for the same field.
//
// Example input:
//
//	{"thread_id":"sample"}
//
// Results:
//   - value: the trimmed string or an empty string for a missing key.
func (values MetadataValues) FirstString(keys ...string) string {
	for _, key := range keys {
		raw, ok := values[key]
		if !ok {
			continue
		}

		var value string
		if json.Unmarshal(raw, &value) == nil && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}

	return ""
}

// ConversationKey reads the client's explicit conversation identifier.
//
// A request ID or a user ID cannot identify a conversation.
//
// Example output:
//
//	"meta:example-thread"
//
// Results:
//   - key: the first explicit conversation key or an empty string.
func (values MetadataValues) ConversationKey() string {
	identifier := values.FirstString(
		"conversation_id",
		"conversationId",
		"composerId",
		"composer_id",
		"thread_id",
		"threadId",
		"chat_id",
		"chatId",
	)
	if identifier == "" {
		return ""
	}

	return "meta:" + identifier
}
