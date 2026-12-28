package antigravity

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"syscall"
	"time"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/retry"
)

const (
	continuationFinish     = "CONTINUATION"
	tokenLimitFinish       = "MAX_TOKENS"
	maxContinuations       = 32
	maxContinuationRetries = 3
	continuationRetryDelay = 100 * time.Millisecond
	maxContinuationWait    = time.Minute
)

type generationTokens struct {
	candidates int
	thoughts   int
}

type streamCheckpoint struct {
	token   string
	pending pendingCall
	tokens  generationTokens
	events  int
}

type streamContinuation struct {
	checkpoint      streamCheckpoint
	checkpointOnLeg bool
	prompt          *streamUsage
	leg             generationTokens
	completed       generationTokens
	continuations   int
	retries         int
	resumed         bool
}

type checkpointEventWriter struct {
	provider.EventWriter

	state *streamTranslator
}

func (writer checkpointEventWriter) WriteEvent(event render.Event) error {
	if err := writer.EventWriter.WriteEvent(event); err != nil {
		slog.Warn("adapter.antigravity.continuation_write_failed")

		return fmt.Errorf("write continuation event: %w", err)
	}

	switch event.(type) {
	case render.ReplayMetadata, *render.ReplayMetadata:
	default:
		writer.state.wroteEvent = true
		writer.state.events++
	}

	return nil
}

func (p *Provider) prepareGeneration(
	ctx context.Context,
	token string,
	envelope CodeAssistEnvelope,
	headers http.Header,
	metadata EnvelopeMetadata,
) (*preparedStream, error) {
	p.linkAgentReports(ctx, &envelope)
	initial, err := prepareStream(ctx, token, envelope, headers)
	if err != nil {
		return nil, err
	}

	initial.recordReply = p.childReplyRecorder(ctx, envelope)
	if limit := envelope.Request.GenerationConfig.MaxOutputTokens; limit != nil {
		initial.outputLimit = *limit
	}

	initial.continueAt = func(ctx context.Context, checkpoint string) (*preparedStream, error) {
		next := envelope
		next.Request.ContinuationToken = checkpoint

		identity := metadata
		identity.UUID = ""
		identity.UnixMillis = p.now().UnixMilli()
		next.RequestID = newRequestID(identity)

		return prepareStream(ctx, token, next, headers)
	}

	return initial, nil
}

func (p *Provider) runGeneration(
	ctx context.Context,
	initial *preparedStream,
	writer provider.EventWriter,
	turn *keepAliveTurn,
) (provider.Result, bool, error) {
	var state streamTranslator
	var progress streamContinuation
	if turn != nil {
		turn.promptBlocked = false
	}

	current := initial

	for {
		terminal, err := p.readGenerationLeg(ctx, current, writer, turn, &state, &progress)
		delay, resume := progress.resumeDelay(initial, &state, err)
		if resume && ctx.Err() != nil {
			resume = false
			err = ctx.Err()
		}

		if !resume {
			if err == nil {
				err = state.finishGeneration(ctx, writer, turn, terminal)
			}

			progress.updateUsage(&state)
			if err == nil && initial.recordReply != nil && state.result.FinishReason == "stop" {
				initial.recordReply(ctx, state.answer.String())
			}

			return state.result, state.wroteEvent || progress.resumed, err
		}

		progress.advance(&state, err == nil)
		progress.updateUsage(&state)

		if waitErr := waitForContinuation(ctx, delay); waitErr != nil {
			return state.result, true, waitErr
		}

		current, err = initial.continueAt(ctx, progress.checkpoint.token)
		if err != nil {
			return state.result, true, err
		}
	}
}

func (p *Provider) readGenerationLeg(
	ctx context.Context,
	prepared *preparedStream,
	writer provider.EventWriter,
	turn *keepAliveTurn,
	state *streamTranslator,
	progress *streamContinuation,
) (bool, error) {
	response, err := p.client.streamPrepared(ctx, prepared)
	if err != nil {
		return false, err
	}

	defer func() { _ = response.Body.Close() }()

	return state.scanGeneration(ctx, response.Body, writer, turn, progress)
}

func waitForContinuation(ctx context.Context, delay time.Duration) error {
	if delay == 0 {
		return nil
	}

	if err := retry.Sleep(ctx, delay); err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.continuation_interrupted", "err", err)

		return fmt.Errorf("wait for Code Assist continuation: %w", err)
	}

	return nil
}

func isContinuationReason(reason string) bool {
	return reason == continuationFinish || reason == tokenLimitFinish
}

func (progress *streamContinuation) observe(response *streamResponse, state *streamTranslator) {
	if progress == nil {
		return
	}

	if usage := response.Usage; usage != nil {
		if !progress.resumed && progress.prompt == nil && hasPromptUsage(usage) {
			progress.prompt = usage
		}

		progress.leg = generationTokens{candidates: usage.Candidates, thoughts: 0}
		if usage.Thoughts != nil {
			progress.leg.thoughts = *usage.Thoughts
		}
	}

	for _, candidate := range response.Candidates {
		token := candidate.ContinuationToken
		if candidate.Index != 0 || token == "" {
			continue
		}

		if _, err := base64.StdEncoding.DecodeString(token); err != nil {
			continue
		}

		if progress.checkpoint.token != token {
			progress.retries = 0
		}

		progress.checkpoint = streamCheckpoint{
			token:   token,
			pending: state.pending,
			tokens:  progress.leg,
			events:  state.events,
		}
		progress.checkpointOnLeg = true

		return
	}
}

func (progress *streamContinuation) resumeDelay(
	initial *preparedStream,
	state *streamTranslator,
	err error,
) (time.Duration, bool) {
	checkpoint := progress.checkpoint
	if initial.continueAt == nil || checkpoint.token == "" || checkpoint.events != state.events ||
		progress.continuations >= maxContinuations {
		return 0, false
	}

	if err == nil {
		return 0, progress.checkpointOnLeg && isContinuationReason(state.rawFinish) &&
			progress.hasBudget(initial.outputLimit, progress.leg)
	}

	if state.translationFailed || progress.retries >= maxContinuationRetries ||
		(state.result.FinishReason != "" && !isContinuationReason(state.rawFinish)) ||
		!progress.hasBudget(initial.outputLimit, checkpoint.tokens) {
		return 0, false
	}

	return interruptionDelay(err)
}

func (progress *streamContinuation) hasBudget(limit int, tokens generationTokens) bool {
	used := progress.completed.candidates + progress.completed.thoughts + tokens.candidates + tokens.thoughts

	return limit <= 0 || used < limit
}

func interruptionDelay(err error) (time.Duration, bool) {
	if errors.Is(err, context.Canceled) {
		return 0, false
	}

	if upstream, ok := errors.AsType[*UpstreamError](err); ok {
		if !upstream.Retryable || upstream.Status == http.StatusTooManyRequests ||
			upstream.Code == "RESOURCE_EXHAUSTED" || upstream.Quota != nil ||
			upstream.RetryAfter > maxContinuationWait {
			return 0, false
		}

		return max(upstream.RetryAfter, continuationRetryDelay), true
	}

	if timed, ok := errors.AsType[net.Error](err); ok && timed.Timeout() {
		return continuationRetryDelay, true
	}

	return continuationRetryDelay, errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE)
}

func (progress *streamContinuation) advance(state *streamTranslator, clean bool) {
	tokens := progress.checkpoint.tokens
	if clean {
		tokens = progress.leg
		progress.continuations++
	} else {
		progress.retries++
	}

	progress.completed.candidates += tokens.candidates
	progress.completed.thoughts += tokens.thoughts
	var empty generationTokens
	progress.leg = empty
	progress.checkpoint.tokens = empty
	progress.checkpointOnLeg = false
	progress.resumed = true

	state.pending = progress.checkpoint.pending
	state.rawFinish = ""
	state.result.FinishReason = ""
}

func (progress *streamContinuation) updateUsage(state *streamTranslator) {
	if !progress.resumed {
		return
	}

	var usage streamUsage
	if progress.prompt != nil {
		usage.Prompt = progress.prompt.Prompt
		usage.Cached = progress.prompt.Cached
	}

	usage.Candidates = progress.completed.candidates + progress.leg.candidates
	thoughts := progress.completed.thoughts + progress.leg.thoughts
	usage.Thoughts = &thoughts
	usage.Total = usage.Prompt + usage.Candidates + thoughts
	state.result.Usage = usage.openAIUsage()
}
