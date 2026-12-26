package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"goodkind.io/clyde/internal/adapter/finishreason"
	"goodkind.io/clyde/internal/adapter/provider"
)

// Code Assist can include a complete function call in one SSE data line.
const (
	maxStreamLineBytes     = 8 << 20
	initialStreamLineBytes = 4 << 10
)

var errMissingResponse = errors.New("stream data omitted the Gemini response")

type streamChunk struct {
	Response *streamResponse `json:"response"`
	TraceID  string          `json:"traceId"`
}

type streamResponse struct {
	Candidates   []streamCandidate `json:"candidates"`
	Usage        *streamUsage      `json:"usageMetadata"`
	ModelVersion string            `json:"modelVersion"`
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
	FunctionCall     *functionCall `json:"functionCall"`
	ThoughtSignature string        `json:"thoughtSignature"`
}

type streamUsage struct {
	Prompt     int  `json:"promptTokenCount"`
	Candidates int  `json:"candidatesTokenCount"`
	Thoughts   *int `json:"thoughtsTokenCount"`
	Total      int  `json:"totalTokenCount"`
	Cached     int  `json:"cachedContentTokenCount"`
}

// ReadStream translates each Gemini SSE data line into adapter events.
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

func scanStream(ctx context.Context, body io.Reader, visit func(streamChunk) (bool, error)) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, initialStreamLineBytes), maxStreamLineBytes)

	for {
		if err := ctx.Err(); err != nil {
			return geminiStreamError(ctx, "read", err)
		}

		if !scanner.Scan() {
			break
		}

		data, ok := bytes.CutPrefix(scanner.Bytes(), []byte("data:"))
		data = bytes.TrimSpace(data)
		if !ok || len(data) == 0 {
			continue
		}

		var chunk streamChunk
		if err := json.Unmarshal(data, &chunk); err != nil {
			return geminiStreamError(ctx, "decode", err)
		}

		if chunk.Response == nil {
			return errMissingResponse
		}

		if done, err := visit(chunk); done || err != nil {
			return err
		}
	}

	if err := scanner.Err(); err != nil {
		return geminiStreamError(ctx, "scan", err)
	}

	if err := ctx.Err(); err != nil {
		return geminiStreamError(ctx, "read", err)
	}

	return nil
}

func geminiStreamError(ctx context.Context, operation string, err error) error {
	slog.WarnContext(ctx, "adapter.antigravity.stream_failed", "operation", operation)

	return fmt.Errorf("%s Gemini stream: %w", operation, err)
}
