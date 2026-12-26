package resolver

import (
	"strings"

	"goodkind.io/clyde/internal/clydeingress"
)

// ConversationKey identifies a client conversation across requests.
//
// Only explicit identifiers and local replay records establish continuity.
// Two new conversations can start with the same user and prompt.
//
// Example output:
//
//	"cursor:chat-42"
//
// Results:
//   - key: a scoped conversation identifier or an empty string.
func (r ResolvedRequest) ConversationKey() string {
	if key := r.Cursor.Context().StrongConversationKey(); key != "" {
		return key
	}

	metadata := r.Cursor.Metadata
	if metadata == nil {
		metadata = r.OpenAI.MetadataValues()
	}

	if key := metadata.ConversationKey(); key != "" {
		return key
	}

	chat := strings.TrimSpace(clydeingress.ChatKey(r.Correlation))
	if chat == "" {
		return ""
	}

	source := clydeingress.ChatKeySource(r.Correlation)
	if source == clydeingress.ChatKeySourceNative {
		return "native:" + chat
	}

	if source == clydeingress.ChatKeySourceAnonymousReplay {
		return "replay:" + chat
	}

	return ""
}

// ConversationWorkspace returns the workspace attached to this request.
//
// A caller can compare it with the previous turn before reusing a context.
//
// Results:
//   - path: the client's trimmed workspace path, or an empty string if absent.
func (r ResolvedRequest) ConversationWorkspace() string {
	return strings.TrimSpace(r.Cursor.WorkspacePath)
}
