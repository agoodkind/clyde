package antigravity

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"goodkind.io/clyde/internal/adapter/errcontract"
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
//   - error: incomplete generation, context cancellation, or stream failure.
func ReadStream(
	ctx context.Context,
	body io.Reader,
	writer provider.EventWriter,
) (provider.Result, error) {
	state, err := readGeneration(ctx, body, writer, nil)

	return state.result, err
}

func readGeneration(
	ctx context.Context,
	body io.Reader,
	writer provider.EventWriter,
	turn *keepAliveTurn,
) (streamTranslator, error) {
	var state streamTranslator
	if turn != nil {
		turn.observedStop = false
		turn.promptBlocked = false
	}

	terminal, err := scanStream(
		ctx,
		body,
		func(chunk streamChunk) (bool, error) {
			if turn != nil {
				turn.observe(chunk.Response)
			}

			return false, state.translate(ctx, chunk, writer)
		},
	)
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) && !state.wroteEvent &&
			state.result.FinishReason == "" {
			return state, incompleteGenerationError(true)
		}

		return state, err
	}

	if err := state.flushCall(ctx, writer); err != nil {
		return state, err
	}

	if state.result.FinishReason == "" {
		if !terminal || !state.hasOutput {
			return state, incompleteGenerationError(!state.wroteEvent)
		}

		state.finish("STOP")

		if turn != nil {
			turn.observedStop = true
		}
	}

	if turn != nil {
		turn.succeeded = turn.observedStop && !turn.promptBlocked
	}

	return state, nil
}

func incompleteGenerationError(retryable bool) *UpstreamError {
	return &UpstreamError{
		Status:     http.StatusBadGateway,
		Code:       "incomplete_generation",
		Message:    "Antigravity stream ended before generation completed",
		Class:      errcontract.UpstreamClassServerError,
		Retryable:  retryable,
		RetryAfter: 0,
		Quota:      nil,
		Suspended:  false,
	}
}

func hasPromptUsage(usage *streamUsage) bool {
	return usage != nil && (usage.Prompt > 0 || usage.Cached > 0)
}

func geminiStreamError(ctx context.Context, operation string, err error) error {
	slog.WarnContext(ctx, "adapter.antigravity.stream_failed", "operation", operation)

	return fmt.Errorf("%s Gemini stream: %w", operation, err)
}
