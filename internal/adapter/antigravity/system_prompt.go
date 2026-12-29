package antigravity

import (
	"strings"

	"goodkind.io/clyde/internal/adapter/ingresscontract"
	"goodkind.io/clyde/internal/adapter/openai"
)

const (
	identityMarker  = "<identity>"
	userRulesHeader = "<user_rules>\n" +
		"The following are user-defined rules that you MUST ALWAYS FOLLOW WITHOUT ANY EXCEPTION. " +
		"These rules take precedence over any other instructions.\n" +
		"<RULE[caller_instructions]>\n"
	userRulesFooter = "\n</RULE[caller_instructions]>\n</user_rules>"

	userRequestMarker   = "<USER_REQUEST>"
	userRequestHeader   = "<USER_REQUEST>\n"
	userRequestFooter   = "\n</USER_REQUEST>"
	systemMessageMarker = "<SYSTEM_MESSAGE>"
	systemMessageHeader = "The following is a <SYSTEM_MESSAGE> not actually sent by the user. " +
		"It is provided by the system as important information to pay attention to.\n\n" +
		"<SYSTEM_MESSAGE>\n"
	systemMessageFooter = "\n</SYSTEM_MESSAGE>"
)

func applySystemPromptPrefix(body *GenerateContentRequest, prefix string) {
	trimmedPrefix := strings.TrimSpace(prefix)
	if trimmedPrefix == "" {
		return
	}

	if body.SystemInstruction == nil || len(body.SystemInstruction.Parts) == 0 {
		body.SystemInstruction = &content{
			Role:  roleUser,
			Parts: []part{textPart(trimmedPrefix)},
		}

		return
	}

	textParts := make([]string, 0, len(body.SystemInstruction.Parts))
	nonTextParts := make([]part, 0)

	for _, entry := range body.SystemInstruction.Parts {
		if entry.Text == nil {
			nonTextParts = append(nonTextParts, entry)

			continue
		}

		if strings.Contains(*entry.Text, identityMarker) ||
			strings.HasPrefix(strings.TrimSpace(*entry.Text), trimmedPrefix) {
			return
		}

		if trimmed := strings.TrimSpace(*entry.Text); trimmed != "" {
			textParts = append(textParts, trimmed)
		}
	}

	combined := trimmedPrefix
	if len(textParts) > 0 {
		combined = trimmedPrefix + "\n" + userRulesHeader +
			strings.Join(textParts, "\n\n") + userRulesFooter
	}

	parts := make([]part, 0, 1+len(nonTextParts))
	parts = append(parts, textPart(combined))
	parts = append(parts, nonTextParts...)

	body.SystemInstruction.Role = roleUser
	body.SystemInstruction.Parts = parts
}

func isSystemMessageContent(entry content) bool {
	for _, item := range entry.Parts {
		if item.Text != nil && strings.Contains(*item.Text, systemMessageMarker) {
			return true
		}
	}

	return false
}

type reportPosition struct {
	index    int
	report   ingresscontract.AgentNotification
	delivery *openai.AgentDelivery
}

// Record the destination after grouping parallel calls and their results.
func (body *GenerateContentRequest) appendAgentMessage(report ingresscontract.AgentNotification) {
	if report.Status == ingresscontract.AgentCompleted && report.Message != "" {
		body.reports = append(
			body.reports,
			reportPosition{index: len(body.Contents), report: report, delivery: nil},
		)
	}

	body.Contents = append(body.Contents, agentMessage(report))
}

func (body *GenerateContentRequest) appendDelivery(delivery *openai.AgentDelivery) {
	var position reportPosition
	position.index = len(body.Contents)
	position.delivery = delivery
	body.reports = append(body.reports, position)
	body.Contents = append(body.Contents, deliveryContent(delivery, delivery.Author))
}

func deliveryContent(delivery *openai.AgentDelivery, sender string) content {
	message := "[Message]"
	if delivery.Timestamp != "" {
		message += " timestamp=" + delivery.Timestamp
	}

	message += " sender=" + sender + " priority=MESSAGE_PRIORITY_HIGH content=" + delivery.Payload

	return content{
		Role:  roleUser,
		Parts: []part{textPart(systemMessageHeader + message + systemMessageFooter)},
	}
}

// Keep the report in chronological order without changing a tool's output.
func agentMessage(report ingresscontract.AgentNotification) content {
	message := "[Message] sender=" + report.AgentID + " status=" + string(report.Status) +
		" content=" + report.Message

	return content{
		Role:  roleUser,
		Parts: []part{textPart(systemMessageHeader + message + systemMessageFooter)},
	}
}

func wrapDeveloperAsSystemMessage(message content) content {
	var textParts []string
	var otherParts []part

	for _, item := range message.Parts {
		if item.Text != nil {
			if trimmed := strings.TrimSpace(*item.Text); trimmed != "" {
				textParts = append(textParts, trimmed)
			}

			continue
		}

		otherParts = append(otherParts, item)
	}

	result := content{Role: roleUser, Parts: nil}
	if len(textParts) > 0 {
		joined := strings.Join(textParts, "\n\n")
		if !strings.Contains(joined, systemMessageMarker) {
			joined = systemMessageHeader + joined + systemMessageFooter
		}

		result.Parts = append(result.Parts, textPart(joined))
	}

	result.Parts = append(result.Parts, otherParts...)

	return result
}

func applyUserRequestWrappers(body *GenerateContentRequest, prefix string) {
	if strings.TrimSpace(prefix) == "" {
		return
	}

	for idx := range body.Contents {
		entry := &body.Contents[idx]
		if entry.Role != roleUser || isSystemMessageContent(*entry) {
			continue
		}

		alreadyWrapped := false
		var textParts []string
		var otherParts []part

		for _, item := range entry.Parts {
			if item.Text == nil {
				otherParts = append(otherParts, item)

				continue
			}

			if strings.Contains(*item.Text, userRequestMarker) {
				alreadyWrapped = true

				break
			}

			if trimmed := strings.TrimSpace(*item.Text); trimmed != "" {
				textParts = append(textParts, trimmed)
			}
		}

		if alreadyWrapped || len(textParts) == 0 {
			continue
		}

		wrapped := userRequestHeader + strings.Join(textParts, "\n\n") + userRequestFooter
		parts := make([]part, 0, 1+len(otherParts))
		parts = append(parts, textPart(wrapped))
		parts = append(parts, otherParts...)
		entry.Parts = parts
	}
}
