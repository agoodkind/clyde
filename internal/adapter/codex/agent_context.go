package codex

import (
	"net/http"
	"strings"

	"goodkind.io/clyde/internal/adapter/ingresscontract"
	"goodkind.io/clyde/internal/adapter/openai"
)

// TranslateResponses reads delegation metadata from a Codex request.
//
// Nested tasks can have different parent and root conversations.
//
// Results:
//   - ParentConversation identifies the agent that assigned the task.
//   - RootConversation identifies the original session.
func TranslateResponses(headers http.Header, messages []openai.ChatMessage) ingresscontract.AgentContext {
	var agents ingresscontract.AgentContext
	thread := strings.TrimSpace(headers.Get("Thread-Id"))
	root := strings.TrimSpace(headers.Get("Session-Id"))
	if thread == "" {
		if root != "" {
			agents.Conversation = ingresscontract.ResponsesThreadKey(root)
		}

		return agents
	}

	agents.Conversation = ingresscontract.ResponsesThreadKey(thread)

	agents.Notifications = subagentNotifications(messages)
	if headers.Get("X-Openai-Subagent") != "collab_spawn" {
		return agents
	}

	parent := strings.TrimSpace(headers.Get("X-Codex-Parent-Thread-Id"))
	if parent == "" || root == "" || thread == parent || thread == root {
		return agents
	}

	agents.ParentConversation = ingresscontract.ResponsesThreadKey(parent)
	agents.RootConversation = ingresscontract.ResponsesThreadKey(root)

	return agents
}
