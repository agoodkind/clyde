package antigravity

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"goodkind.io/clyde/internal/adapter/finishreason"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/replay"
)

var (
	errMalformedFunctionCall = errors.New("the model returned a malformed function call")
	errUnexpectedToolCall    = errors.New("the model returned an unexpected tool call")
)

type streamTranslator struct {
	result            provider.Result
	pending           pendingCall
	wroteEvent        bool
	hasOutput         bool
	rawFinish         string
	events            int
	translationFailed bool
	answer            strings.Builder
	emitted           map[citation]bool
}

func (state *streamTranslator) translate(
	ctx context.Context,
	chunk streamChunk,
	writer provider.EventWriter,
) error {
	response := chunk.Response
	if response.Usage != nil {
		state.result.Usage = response.Usage.openAIUsage()
	}

	if chunk.TraceID != "" {
		state.result.UpstreamResponseID = chunk.TraceID
	}

	if feedback := response.PromptFeedback; feedback != nil && feedback.BlockReason != "" &&
		feedback.BlockReason != "BLOCK_REASON_UNSPECIFIED" {
		state.result.FinishReason = "content_filter"
		state.rawFinish = ""
		reason := cmp.Or(feedback.BlockReasonMessage, feedback.BlockReason)
		state.wroteEvent = true
		if err := writer.WriteEvent(render.RefusalDelta{Text: reason}); err != nil {
			return geminiStreamError(ctx, "write refusal for", err)
		}

		return nil
	}

	for _, candidate := range response.Candidates {
		if candidate.Index != 0 {
			continue
		}

		if candidate.FinishReason == "MALFORMED_FUNCTION_CALL" {
			return errMalformedFunctionCall
		}

		if candidate.FinishReason == "UNEXPECTED_TOOL_CALL" {
			return errUnexpectedToolCall
		}

		for _, part := range candidate.Content.Parts {
			if err := state.writePart(ctx, part, writer); err != nil {
				return err
			}
		}

		if err := state.writeSources(ctx, candidate, writer); err != nil {
			return err
		}

		if candidate.FinishReason != "" && candidate.FinishReason != "FINISH_REASON_UNSPECIFIED" {
			if !isContinuationReason(candidate.FinishReason) {
				if err := state.flushCall(ctx, writer); err != nil {
					return err
				}
			}

			state.finish(candidate.FinishReason)
		}
	}

	return nil
}

func (state *streamTranslator) finish(reason string) {
	state.rawFinish = reason
	if reason == continuationFinish {
		reason = tokenLimitFinish
	}

	state.result.FinishReason = finishreason.FromGemini(reason)
	if reason == "STOP" && state.result.ToolCallCount > 0 {
		state.result.FinishReason = "tool_calls"
	}
}

func (usage streamUsage) openAIUsage() openai.Usage {
	var result openai.Usage
	result.PromptTokens = usage.Prompt
	result.CompletionTokens = usage.Candidates
	result.TotalTokens = usage.Total
	result.PromptTokensDetails = &openai.PromptTokensDetails{
		CachedTokens:     usage.Cached,
		CacheWriteTokens: new(0),
	}

	reasoning := 0
	if usage.Thoughts != nil {
		reasoning = *usage.Thoughts
	}

	result.CompletionTokens += reasoning
	result.CompletionTokensDetails = &openai.CompletionTokensDetails{ReasoningTokens: reasoning}

	return result
}

func (state *streamTranslator) writeCompletePart(
	ctx context.Context,
	part streamPart,
	writer provider.EventWriter,
) error {
	var event render.Event
	var metadata *render.ReplayMetadata
	switch {
	case part.InlineData != nil:
		state.wroteEvent = true
		state.hasOutput = true

		return WriteGenerated(
			ctx,
			writer,
			&state.answer,
			part.InlineData.MIMEType,
			part.InlineData.Data,
		)
	case part.FunctionCall != nil:
		call := part.FunctionCall
		callID := call.ID
		if callID == "" {
			callID = replay.NewID()
		}

		arguments := string(call.Args)
		if arguments == "" {
			arguments = "{}"
		}

		event = render.ToolCallDelta{
			ToolCalls: []openai.ToolCall{
				{
					Index:    state.result.ToolCallCount,
					Type:     functionToolType,
					ID:       callID,
					Function: openai.ToolCallFunction{Name: call.Name, Arguments: arguments},
				},
			},
			NativePatchInput: nil,
		}
		if part.ThoughtSignature != "" {
			metadata = &render.ReplayMetadata{
				Part: toolSignaturePart(callID, part.ThoughtSignature),
			}
		}

		state.result.ToolCallCount++
		if !slices.Contains(state.result.ToolCallNames, call.Name) {
			state.result.ToolCallNames = append(state.result.ToolCallNames, call.Name)
		}
	case part.Thought:
		state.result.ReasoningSignaled = true
		var delta render.ReasoningDelta
		delta.Text = part.Text
		event = delta
		if part.ThoughtSignature != "" {
			metadata = &render.ReplayMetadata{
				Part: thoughtSignaturePart(part.ThoughtSignature),
			}
		}
	case part.Text != "":
		state.answer.WriteString(part.Text)
		event = render.TextDelta{Text: part.Text}
		if part.ThoughtSignature != "" {
			metadata = &render.ReplayMetadata{
				Part: thoughtSignaturePart(part.ThoughtSignature),
			}
		}
	case part.ThoughtSignature != "":
		state.wroteEvent = true
		if err := writer.WriteEvent(render.ReplayMetadata{
			Part: thoughtSignaturePart(part.ThoughtSignature),
		}); err != nil {
			return geminiStreamError(ctx, "write thought signature for", err)
		}

		return nil
	default:
		return nil
	}

	state.wroteEvent = true
	state.hasOutput = state.hasOutput || part.Text != "" || part.FunctionCall != nil
	if err := writer.WriteEvent(event); err != nil {
		return geminiStreamError(ctx, "write event for", err)
	}

	if metadata != nil {
		if err := writer.WriteEvent(*metadata); err != nil {
			return geminiStreamError(ctx, "write replay metadata for", err)
		}
	}

	return nil
}

func toolSignaturePart(id, signature string) render.SyntheticPart {
	var part render.SyntheticPart
	part.Kind = render.SyntheticToolSignature
	part.Ref = id
	part.Signature = signature
	part.Origin = render.OriginAntigravity

	return part
}

func thoughtSignaturePart(signature string) render.SyntheticPart {
	var part render.SyntheticPart
	part.Kind = render.SyntheticThoughtSignature
	part.Signature = signature
	part.Origin = render.OriginAntigravity

	return part
}
