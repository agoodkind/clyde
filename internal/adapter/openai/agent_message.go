package openai

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"goodkind.io/clyde/internal/adapter/content"
)

// ResponsesInputTypeAgentMessage identifies communication between agents.
const ResponsesInputTypeAgentMessage = "agent_message"

var (
	errAgentAddress   = errors.New("agent_message requires valid author and recipient paths")
	errAgentContent   = errors.New("agent_message requires readable input_text content")
	errAgentTimestamp = errors.New("agent_message requires an RFC3339 timestamp when present")
	errAgentEncrypted = errors.New(
		"cannot translate encrypted agent_message content; resend the task as plaintext",
	)
	errAgentEnvelope = errors.New(
		"agent_message sender or task does not match its author and recipient",
	)
)

// DeliveryKind distinguishes assignments, messages and terminal reports.
type DeliveryKind string

// Codex includes the message kind in the delivery header.
const (
	NewTask DeliveryKind = "NEW_TASK"
	AgentMail DeliveryKind = "MESSAGE"
	FinalAnswer DeliveryKind = "FINAL_ANSWER"
)

// AgentDelivery preserves the addresses and original payload.
type AgentDelivery struct {
	Author    string
	Recipient string
	Kind      DeliveryKind
	Payload   string
	// Timestamp records UTC in RFC3339 format when the sender supplies a time.
	Timestamp string
}

type agentMessagePart struct {
	Type string  `json:"type"`
	Text *string `json:"text"`
}

// AgentMessage converts an agent delivery to a user message.
//
// The message retains its sender and recipient without system privileges.
//
// Results:
//   - message contains the attributed text.
//   - handled identifies an agent item even when conversion fails.
//   - error identifies unreadable content without revealing the payload.
func (item ResponsesInputMessage) AgentMessage() (ChatMessage, bool, error) {
	var message ChatMessage
	if item.Type != ResponsesInputTypeAgentMessage {
		return message, false, nil
	}

	for _, address := range []string{item.Author, item.Recipient} {
		if !validAgentPath(address) {
			return message, true, errAgentAddress
		}
	}

	text, err := item.agentText()
	if err != nil {
		return message, true, err
	}

	delivery, err := item.delivery(text)
	if err != nil {
		return message, true, err
	}

	encoded, err := json.Marshal(delivery.attributedText())
	if err != nil {
		slog.Warn("adapter.agent.encode_failed", "err", err)

		return message, true, fmt.Errorf("encode agent_message: %w", err)
	}

	message.Role = string(content.RoleUser)
	message.Content = encoded
	message.Agent = delivery

	return message, true, nil
}

func (item ResponsesInputMessage) agentText() (string, error) {
	var parts []agentMessagePart
	if json.Unmarshal(item.Content, &parts) != nil {
		return "", errAgentContent
	}

	var text strings.Builder
	for index, part := range parts {
		if part.Type == "encrypted_content" {
			slog.Warn("adapter.agent.opaque_content", "index", index)

			return "", fmt.Errorf("content[%d]: %w", index, errAgentEncrypted)
		}

		if part.Type != string(responsesInputPartInputText) || part.Text == nil {
			slog.Warn("adapter.agent.invalid_content", "index", index)

			return "", fmt.Errorf("content[%d]: %w", index, errAgentContent)
		}

		text.WriteString(*part.Text)
	}

	return text.String(), nil
}

func (item ResponsesInputMessage) delivery(text string) (*AgentDelivery, error) {
	var agent AgentDelivery
	agent.Author = item.Author
	agent.Recipient = item.Recipient
	agent.Kind = AgentMail
	agent.Payload = text
	if len(item.Timestamp) != 0 {
		var timestamp *time.Time
		if json.Unmarshal(item.Timestamp, &timestamp) != nil {
			return nil, errAgentTimestamp
		}

		if timestamp != nil {
			agent.Timestamp = timestamp.UTC().Format(time.RFC3339Nano)
		}
	}

	if envelope, found := strings.CutPrefix(text, "Message Type: "); found {
		kind, body, _ := strings.Cut(envelope, "\n")
		payload, matches := strings.CutPrefix(body, agent.address())
		if !matches {
			return nil, errAgentEnvelope
		}

		switch DeliveryKind(kind) {
		case NewTask, AgentMail, FinalAnswer:
			agent.Kind = DeliveryKind(kind)
		default:
			return nil, errAgentEnvelope
		}

		agent.Payload = payload
	}

	if strings.TrimSpace(agent.Payload) == "" {
		return nil, errAgentContent
	}

	return &agent, nil
}

func (agent *AgentDelivery) address() string {
	return "Task name: " + agent.Recipient + "\nSender: " + agent.Author + "\nPayload:\n"
}

func (agent *AgentDelivery) attributedText() string {
	return "Message Type: " + string(agent.Kind) + "\n" + agent.address() + agent.Payload
}
