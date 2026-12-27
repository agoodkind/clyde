package clitransport

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"strings"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
)

// A stamp covers the previous input and its visible reply. Keep only
// digests after the request, even when the transcript includes attachments.
type historyStamp struct {
	input  [sha256.Size]byte
	answer [sha256.Size]byte
	valid  bool
}

func stampHistory(req resolver.ResolvedRequest, output *predictionWriter) historyStamp {
	var stamp historyStamp
	stamp.input, stamp.valid = historyDigest(req, req.OpenAI.Messages)
	stamp.answer = [sha256.Size]byte(output.answer.Sum(nil))

	return stamp
}

func (s historyStamp) matches(req resolver.ResolvedRequest) bool {
	messages := req.OpenAI.Messages
	count := len(messages)
	if !s.valid || count < 3 || messages[count-1].Role != "user" {
		return false
	}

	prior := messages[count-2]
	if prior.Role != "assistant" {
		return false
	}

	reply, plain := historyText(prior)
	if !plain || sha256.Sum256([]byte(reply)) != s.answer {
		return false
	}

	digest, ok := historyDigest(req, messages[:count-2])

	return ok && s.input == digest
}

// A replay may repeat the visible text in different segments. Every
// segment must contain only that text, in the original order.
func historyText(message openai.ChatMessage) (string, bool) {
	text, plain := message.PlainContentText()
	if !plain || message.ReplayParts == nil {
		return text, plain
	}

	remaining := text

	for _, part := range message.ReplayParts {
		var expected render.SyntheticPart
		expected.Kind = render.SyntheticKindText
		expected.Body = part.Body
		if part != expected {
			return "", false
		}

		var matches bool
		remaining, matches = strings.CutPrefix(remaining, part.Body)
		if !matches {
			return "", false
		}
	}

	return text, remaining == ""
}

type generationSettings struct {
	Model        string                   `json:"model"`
	Effort       resolver.Effort          `json:"effort"`
	Instructions string                   `json:"instructions"`
	Workspace    string                   `json:"workspace"`
	Chat         openai.ChatRequest       `json:"chat"`
	Responses    *openai.ResponsesRequest `json:"responses"`
}

func historyDigest(
	req resolver.ResolvedRequest,
	messages []openai.ChatMessage,
) ([sha256.Size]byte, bool) {
	var digest [sha256.Size]byte
	if len(messages) == 0 {
		return digest, false
	}

	chat := req.OpenAI
	chat.Messages = nil
	chat.Input = nil
	chat.Metadata = nil
	chat.Stream = false
	chat.StreamOptions = nil
	settings := generationSettings{
		Model:        req.Model,
		Effort:       req.ProviderEffort(),
		Instructions: req.Instructions,
		Workspace:    req.ConversationWorkspace(),
		Chat:         chat,
		Responses:    nil,
	}
	if req.Responses != nil {
		response := *req.Responses
		response.Input = nil
		response.Metadata = nil
		response.PreviousResponseID = nil
		response.Stream = nil
		response.StreamOptions = nil
		settings.Responses = &response
	}

	hasher := sha256.New()
	encoder := json.NewEncoder(hasher)
	if encoder.Encode(settings) != nil {
		return digest, false
	}

	for i := range messages {
		message := messages[i]
		if text, plain := historyText(message); plain {
			content, err := json.Marshal(text)
			if err != nil {
				return digest, false
			}

			message.Content = content
			message.ReplayParts = nil
		}

		if encoder.Encode(&message) != nil || encoder.Encode(message.ReplayParts) != nil {
			return digest, false
		}
	}

	return [sha256.Size]byte(hasher.Sum(nil)), true
}

type predictionWriter struct {
	target provider.EventWriter
	answer hash.Hash
}

func newPredictionWriter(target provider.EventWriter) *predictionWriter {
	return &predictionWriter{target: target, answer: sha256.New()}
}

func (w *predictionWriter) WriteEvent(event render.Event) error {
	if w.target != nil {
		if err := w.target.WriteEvent(event); err != nil {
			slog.Warn("clitransport.prediction.write_failed", "error_type", fmt.Sprintf("%T", err))

			return fmt.Errorf("write prediction: %w", err)
		}
	}

	switch part := event.(type) {
	case render.TextDelta:
		if w.answer != nil {
			_, _ = io.WriteString(w.answer, part.Text)
		}
	case render.RefusalDelta, render.ToolCallDelta:
		w.answer = nil
	}

	return nil
}

func (w *predictionWriter) Flush() error {
	if w.target == nil {
		return nil
	}

	if err := w.target.Flush(); err != nil {
		slog.Warn("clitransport.prediction.flush_failed", "error_type", fmt.Sprintf("%T", err))

		return fmt.Errorf("flush prediction: %w", err)
	}

	return nil
}

func (w *predictionWriter) reusable() bool {
	return w.answer != nil && [sha256.Size]byte(w.answer.Sum(nil)) != sha256.Sum256(nil)
}
