package antigravity

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"goodkind.io/clyde/internal/adapter/finishreason"
	"goodkind.io/clyde/internal/adapter/provider"
)

var errMissingResponse = errors.New("stream data omitted the Gemini response")

type streamChunk struct {
	Response *streamResponse `json:"response"`
	TraceID  string          `json:"traceId"`
}

type streamResponse struct {
	Candidates     []streamCandidate `json:"candidates"`
	Usage          *streamUsage      `json:"usageMetadata"`
	ModelVersion   string            `json:"modelVersion"`
	PromptFeedback *promptFeedback   `json:"promptFeedback"`
}

type promptFeedback struct {
	BlockReason        string `json:"blockReason"`
	BlockReasonMessage string `json:"blockReasonMessage"`
}

type streamCandidate struct {
	Index   int `json:"index"`
	Content struct {
		Parts []streamPart `json:"parts"`
	} `json:"content"`
	FinishReason string `json:"finishReason"`
}

type streamPart struct {
	Text             string        `json:"text"`
	Thought          bool          `json:"thought"`
	FunctionCall     *streamedCall `json:"functionCall"`
	ThoughtSignature string        `json:"thoughtSignature"`
}

type streamUsage struct {
	Prompt     int  `json:"promptTokenCount"`
	Candidates int  `json:"candidatesTokenCount"`
	Thoughts   *int `json:"thoughtsTokenCount"`
	Total      int  `json:"totalTokenCount"`
	Cached     int  `json:"cachedContentTokenCount"`
}

// ReadStream translates complete Gemini stream events into adapter events.
//
// Callers supply a response body that honors ctx while waiting for frames.
//
// Results:
//   - result: accumulated usage, tool metadata, finish reason, and trace ID.
//   - error: context cancellation, JSON decode, scanner, or writer failure.
func ReadStream(
	ctx context.Context,
	body io.Reader,
	writer provider.EventWriter,
) (provider.Result, error) {
	return readGeneration(ctx, body, writer, nil)
}

func readGeneration(
	ctx context.Context,
	body io.Reader,
	writer provider.EventWriter,
	turn *keepAliveTurn,
) (provider.Result, error) {
	var state streamTranslator
	err := scanStream(
		ctx,
		body,
		func(chunk streamChunk) (bool, error) {
			if turn != nil && hasPromptUsage(chunk.Response.Usage) {
				turn.promptRead()
			}

			return false, state.translate(ctx, chunk, writer)
		},
	)
	if err != nil {
		return state.result, err
	}

	if err := state.flushCall(ctx, writer); err != nil {
		return state.result, err
	}

	if state.result.FinishReason == "" {
		state.result.FinishReason = finishreason.FromGemini("")
	}

	if turn != nil {
		turn.succeeded = true
	}

	return state.result, nil
}

func hasPromptUsage(usage *streamUsage) bool {
	return usage != nil && (usage.Prompt > 0 || usage.Cached > 0)
}

func geminiStreamError(ctx context.Context, operation string, err error) error {
	slog.WarnContext(ctx, "adapter.antigravity.stream_failed", "operation", operation)

	return fmt.Errorf("%s Gemini stream: %w", operation, err)
}
