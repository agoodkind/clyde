package ingresscontract

import (
	"net/http"

	"goodkind.io/clyde/internal/adapter/openai"
)

// ResponsesTranslator reads thread identity and agent reports.
type ResponsesTranslator func(http.Header, []openai.ChatMessage) AgentContext

// AgentContext identifies the conversations involved in a delegated task.
type AgentContext struct {
	Conversation       string
	ParentConversation string
	RootConversation   string
	// Notifications maps each report to its index in the projected chat history.
	Notifications map[int]AgentNotification
}

// AgentStatus identifies the outcome of a delegated task.
type AgentStatus string

// Agents report these terminal states to their parent.
const (
	AgentCompleted AgentStatus = "completed"
	AgentErrored   AgentStatus = "errored"
	AgentShutdown  AgentStatus = "shutdown"
	AgentNotFound  AgentStatus = "not_found"
)

// AgentNotification records the outcome that an agent reports to its parent.
type AgentNotification struct {
	SourceConversation string
	AgentID            string
	Status             AgentStatus
	Message            string
}

// ResponsesThreadKey identifies a thread for replay and generation.
//
// The adapter uses this key for the active thread and its ancestors.
//
// Example output:
//
//	responses:thread:example
func ResponsesThreadKey(id string) string {
	return "responses:thread:" + id
}
