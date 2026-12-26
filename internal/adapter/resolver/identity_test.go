package resolver

import (
	"encoding/json"
	"testing"

	"goodkind.io/clyde/internal/adapter/cursor"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/clydeingress"
)

func TestConversationKeyIgnoresWeakIdentity(t *testing.T) {
	var req ResolvedRequest
	req.RequestID = "request-id"
	req.OpenAI.User = "same-user"
	req.OpenAI.Metadata = json.RawMessage(`{"cursorGenerationId":"turn","requestId":"request"}`)
	req.OpenAI.Messages = []openai.ChatMessage{{Role: "user", Content: json.RawMessage(`"hello"`)}}
	req.Cursor = cursor.TranslateRequest(req.OpenAI)
	req.Correlation = clydeingress.WithChatIdentity(
		req.Correlation,
		"same-prompt",
		clydeingress.ChatKeySourceDerived,
		"root",
		"branch",
	)
	if key := req.ConversationKey(); key != "" {
		t.Fatalf("weak identity selected %q", key)
	}

	req.Cursor.WorkspacePath = " /project "
	if path := req.ConversationWorkspace(); path != "/project" {
		t.Fatalf("workspace = %q", path)
	}
}

func TestConversationKeyPrefersExplicitMetadata(t *testing.T) {
	for _, name := range []string{
		"conversation_id",
		"conversationId",
		"composerId",
		"composer_id",
		"thread_id",
		"threadId",
		"chat_id",
		"chatId",
	} {
		var req ResolvedRequest
		req.OpenAI.Metadata = json.RawMessage(`{"` + name + `":" sample "}`)
		req.Correlation = clydeingress.WithChatIdentity(
			req.Correlation,
			"random",
			clydeingress.ChatKeySourceAnonymousReplay,
			"",
			"",
		)
		if key := req.ConversationKey(); key != "meta:sample" {
			t.Errorf("%s produced %q", name, key)
		}
	}

	var req ResolvedRequest
	req.OpenAI.Metadata = json.RawMessage(
		`{"conversation_id":false,"conversationId":" ","composer_id":"composer","thread_id":"thread"}`,
	)
	req.Cursor = cursor.TranslateRequest(req.OpenAI)
	if key := req.ConversationKey(); key != "meta:composer" {
		t.Fatalf("metadata key = %q", key)
	}

	req.Cursor.ConversationID = "native"
	if key := req.ConversationKey(); key != "cursor:native" {
		t.Fatalf("Cursor key = %q", key)
	}
}
