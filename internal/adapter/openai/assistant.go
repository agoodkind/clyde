package openai

import (
	"encoding/json"
	"fmt"
	"log/slog"

	"goodkind.io/clyde/internal/adapter/content"
	"goodkind.io/clyde/internal/clock"
)

// CollectedMessage contains the assistant output for one completed prediction.
type CollectedMessage struct {
	Text        string
	Reasoning   string
	Refusal     string
	ToolCalls   []ToolCall
	Annotations []MessageAnnotation
}

// ChatCompletion builds one non-streaming Chat Completions response.
//
// Encode the answer as JSON before attaching it to the message. Terminal
// escape characters require JSON escapes even inside plain text.
//
// Results:
//   - response: one assistant choice and the reported token counts.
//   - error: the answer could not be encoded.
func (m CollectedMessage) ChatCompletion(
	requestID string,
	model string,
	fingerprint string,
	finish string,
	usage Usage,
) (ChatResponse, error) {
	text, err := json.Marshal(m.Text)
	if err != nil {
		slog.Warn("adapter.openai.encode_answer_failed", "err", err)

		return ChatResponse{}, fmt.Errorf("encode assistant text: %w", err)
	}

	var message ChatMessage
	message.Role = string(content.RoleAssistant)
	message.Content = text
	message.ToolCalls = m.ToolCalls
	message.Reasoning = m.Reasoning
	message.ReasoningContent = m.Reasoning
	message.Refusal = m.Refusal
	message.Annotations = m.Annotations

	return ChatResponse{
		ID:                requestID,
		Object:            "chat.completion",
		Created:           clock.Now().Unix(),
		Model:             model,
		SystemFingerprint: fingerprint,
		Choices: []ChatChoice{
			{Index: 0, Message: message, FinishReason: finish, Logprobs: nil},
		},
		Usage: &usage,
	}, nil
}
