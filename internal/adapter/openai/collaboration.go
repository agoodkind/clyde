package openai

import (
	"encoding/json/v2"
	"regexp"
	"strings"
)

var (
	projectedSpawnAgent   = ProjectFunctionName("collaboration", string(spawnAgent))
	projectedFollowupTask = ProjectFunctionName("collaboration", string(followupTask))
	projectedSendMessage  = ProjectFunctionName("collaboration", string(sendMessage))
	agentName             = regexp.MustCompile(`^[a-z0-9_]+$`)
)

type collaborationArguments struct {
	TaskName string `json:"task_name"`
	Target   string `json:"target"`
	Message  string `json:"message"`
}

// CollaborationTarget resolves a collaboration call relative to its author.
//
// Only calls in the collaboration namespace identify agent deliveries.
//
// Results:
//   - delivery contains the absolute task paths and exact message text.
//   - ok reports whether the call identifies a delivery.
func CollaborationTarget(call ToolCall, author string) (AgentDelivery, bool) {
	var delivery AgentDelivery

	switch call.Function.Name {
	case projectedSpawnAgent, projectedFollowupTask:
		delivery.Kind = NewTask
	case projectedSendMessage:
		delivery.Kind = AgentMail
	default:
		return delivery, false
	}

	var args collaborationArguments
	if !validAgentPath(author) || json.Unmarshal([]byte(call.Function.Arguments), &args) != nil ||
		strings.TrimSpace(args.Message) == "" {
		return delivery, false
	}

	recipient := args.Target
	if call.Function.Name == projectedSpawnAgent {
		if !validAgentName(args.TaskName) {
			return delivery, false
		}

		recipient = args.TaskName
	}

	if !strings.HasPrefix(recipient, "/") {
		recipient = author + "/" + recipient
	}

	if !validAgentPath(recipient) {
		return delivery, false
	}

	delivery.Author = author
	delivery.Recipient = recipient
	delivery.Payload = args.Message

	return delivery, true
}

func validAgentPath(path string) bool {
	if path == "/root" || path == "/morpheus" {
		return true
	}

	children, ok := strings.CutPrefix(path, "/root/")
	if !ok {
		return false
	}

	for name := range strings.SplitSeq(children, "/") {
		if !validAgentName(name) {
			return false
		}
	}

	return true
}

func validAgentName(name string) bool {
	return name != "root" && agentName.MatchString(name)
}
