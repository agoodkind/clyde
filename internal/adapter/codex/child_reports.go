package codex

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"

	"github.com/google/uuid"

	"goodkind.io/clyde/internal/adapter/content"
	"goodkind.io/clyde/internal/adapter/ingresscontract"
	"goodkind.io/clyde/internal/adapter/openai"
)

type spawnReply struct {
	AgentID string `json:"agent_id"`
}

var projectedSpawnName = openai.ProjectFunctionName(
	"multi_agent_v1",
	string(subagentToolNameSpawnAgent),
)

type subagentNotification struct {
	AgentPath string `json:"agent_path"`
	// Codex AgentStatus encodes a terminal state as a string or a single-key object.
	Status jsontext.Value `json:"status"`
}

// Only earlier spawn_agent replies identify senders in this history.
func subagentNotifications(
	messages []openai.ChatMessage,
) map[int]ingresscontract.AgentNotification {
	pending := make(map[string]bool)
	agents := make(map[string]bool)
	var reports map[int]ingresscontract.AgentNotification

	for index := range messages {
		message := &messages[index]

		switch content.Role(message.Role) {
		case content.RoleSystem, content.RoleDeveloper, content.RoleFunction:
			continue
		case content.RoleAssistant:
			for _, call := range message.ToolCalls {
				if call.ID == "" {
					continue
				}

				switch call.Function.Name {
				case string(subagentToolNameSpawnAgent), projectedSpawnName:
					pending[call.ID] = true
				}
			}
		case content.RoleTool:
			if !pending[message.ToolCallID] {
				continue
			}

			delete(pending, message.ToolCallID)

			if id := spawnedAgentID(message); id != "" {
				agents[id] = true
			}
		case content.RoleUser:
			if len(agents) == 0 {
				continue
			}

			report := parseSubagentNotification(singleText(message))
			if !agents[report.AgentID] {
				continue
			}

			if reports == nil {
				reports = make(map[int]ingresscontract.AgentNotification)
			}

			reports[index] = report
		}
	}

	return reports
}

func singleText(message *openai.ChatMessage) string {
	parts, _ := openai.NormalizeContent(message.Content)
	if len(parts) != 1 || parts[0].Type != string(contentPartTypeText) {
		return ""
	}

	return strings.TrimSpace(parts[0].Text)
}

func spawnedAgentID(message *openai.ChatMessage) string {
	var reply spawnReply
	if err := json.Unmarshal([]byte(singleText(message)), &reply); err != nil {
		return ""
	}

	id, err := uuid.Parse(reply.AgentID)
	if err != nil || id == uuid.Nil || id.String() != reply.AgentID {
		return ""
	}

	return reply.AgentID
}

func parseSubagentNotification(text string) ingresscontract.AgentNotification {
	var invalid ingresscontract.AgentNotification

	body, opened := strings.CutPrefix(text, "<subagent_notification>")
	body, closed := strings.CutSuffix(body, "</subagent_notification>")
	if !opened || !closed {
		return invalid
	}

	var notice subagentNotification
	if err := json.Unmarshal([]byte(body), &notice, json.RejectUnknownMembers(true)); err != nil {
		return invalid
	}

	report := ingresscontract.AgentNotification{
		SourceConversation: ingresscontract.ResponsesThreadKey(notice.AgentPath),
		AgentID:            notice.AgentPath,
		Status:             "",
		Message:            "",
	}

	if notice.Status.Kind() == '"' {
		if err := json.Unmarshal(notice.Status, &report.Status); err != nil ||
			(report.Status != ingresscontract.AgentShutdown && report.Status != ingresscontract.AgentNotFound) {
			return invalid
		}

		return report
	}

	var result map[ingresscontract.AgentStatus]*string
	if err := json.Unmarshal(notice.Status, &result); err != nil || len(result) != 1 {
		return invalid
	}

	if value, ok := result[ingresscontract.AgentCompleted]; ok {
		report.Status = ingresscontract.AgentCompleted
		if value != nil {
			report.Message = *value
		}

		return report
	}

	value := result[ingresscontract.AgentErrored]
	if value == nil {
		return invalid
	}

	report.Status = ingresscontract.AgentErrored
	report.Message = *value

	return report
}
