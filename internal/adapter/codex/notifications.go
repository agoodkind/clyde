package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"goodkind.io/clyde/internal/adapter/clitransport"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/config"
)

type cliEventMethod string

const (
	cliTurnDone     cliEventMethod = "turn/completed"
	cliThreadClosed cliEventMethod = "thread/closed"
	cliText         cliEventMethod = "item/agentMessage/delta"
	cliSummary      cliEventMethod = "item/reasoning/summaryTextDelta"
	cliReasoning    cliEventMethod = "item/reasoning/textDelta"
	cliItemDone     cliEventMethod = "rawResponseItem/completed"
	cliResponseDone cliEventMethod = "rawResponse/completed"
	cliUsage        cliEventMethod = "thread/tokenUsage/updated"
)

type cliTurnResponse struct {
	Turn struct {
		ID     string              `json:"id"`
		Status string              `json:"status"`
		Error  *transportErrorBody `json:"error"`
	} `json:"turn"`
}

type cliStream struct {
	input  cliInput
	parser *sseEventParser
	result provider.Result
}

func newCLIStream(
	ctx context.Context,
	writer provider.EventWriter,
	cfg config.AdapterCodex,
) *cliStream {
	var stream cliStream
	var logCtx sseInstrumentationContext
	stream.parser = newSSEEventParser(ctx, writer.WriteEvent, logCtx)
	stream.parser.dropEncryptedContent = cfg.Reasoning.ResolvedRoundTripEncrypted() == config.CodexRoundTripEncryptedDrop
	stream.result.FinishReason = "stop"

	return &stream
}

var errCLIEvent = errors.New("invalid Codex app-server event")

func (s *cliStream) consume(msg clitransport.RPCEnvelope) (bool, error) {
	switch cliEventMethod(msg.Method) {
	case cliTurnDone:
		return true, cliCompletionError(msg.Params)
	case cliThreadClosed:
		return true, errCLITurnLost
	case cliText, cliSummary, cliReasoning:
		return false, s.delta(msg)
	case cliItemDone:
		var raw struct {
			Item transportItem `json:"item"`
		}
		if json.Unmarshal(msg.Params, &raw) != nil {
			return false, errCLIEvent
		}

		if raw.Item.string("type") == string(codexItemTypeFunctionCall) {
			return false, s.emitTool(raw.Item)
		}

		if raw.Item.string("type") == string(codexItemTypeReasoning) {
			return false, s.parser.handleReasoningOutputItem(
				string(codexSSEEventOutputItemDone),
				raw.Item,
			).Err
		}
	case cliResponseDone:
		var raw struct {
			ResponseID string         `json:"responseId"`
			Usage      *RPCTokenUsage `json:"usage"`
		}
		if json.Unmarshal(msg.Params, &raw) != nil {
			return false, errCLIEvent
		}

		s.result.UpstreamResponseID = raw.ResponseID
		if raw.Usage != nil {
			s.result.Usage = raw.Usage.openAIUsage()
		}

		// The caller decides whether a second prediction is necessary.
		return true, nil
	case cliUsage:
		var usage RPCThreadTokenUsageUpdatedNotification
		if json.Unmarshal(msg.Params, &usage) != nil {
			return false, errCLIEvent
		}

		if s.result.Usage.TotalTokens == 0 {
			s.result.Usage = usage.TokenUsage.Last.openAIUsage()
		}
	}

	return false, nil
}

func (s *cliStream) emitTool(item transportItem) error {
	// With serial execution the harness requests a new prediction after
	// the first tool result. Continue reading the current response for usage.
	if s.input.serial && s.result.ToolCallCount > 0 {
		return nil
	}

	call, err := s.input.toolCall(
		item.string("call_id"),
		item.string("name"),
		json.RawMessage(item.string("arguments")),
	)
	if err != nil {
		return cliFailure(http.StatusBadGateway, "Codex requested an invalid or undeclared tool.")
	}

	call.Index = s.result.ToolCallCount
	s.result.ToolCallCount++
	s.parser.observeActualToolCallName(call.Function.Name)
	s.result.ToolCallNames = s.parser.out.ToolCallNames
	s.result.HasSubagentToolCall = s.parser.out.HasSubagentToolCall
	s.result.FinishReason = "tool_calls"

	return s.parser.emitNormalized(render.ToolCallDelta{
		ToolCalls:        []openai.ToolCall{call},
		NativePatchInput: nil,
	})
}

func (s *cliStream) delta(msg clitransport.RPCEnvelope) error {
	var data struct {
		RPCOutputDeltaNotification

		SummaryIndex *int `json:"summaryIndex"`
	}
	if json.Unmarshal(msg.Params, &data) != nil {
		return errCLIEvent
	}

	var event transportStreamEvent
	event.ItemID = data.ItemID
	event.Delta = data.Delta
	event.SummaryIndex = data.SummaryIndex
	if cliEventMethod(msg.Method) == cliText {
		return s.parser.handleOutputTextDelta(event).Err
	}

	return s.parser.handleReasoningDelta(msg.Method, event).Err
}

func (u RPCTokenUsage) openAIUsage() openai.Usage {
	var raw completedResponse
	raw.Response.Usage = &completedUsage{
		InputTokens: u.InputTokens,
		InputTokensDetails: &completedInputTokensDetails{
			CachedTokens:     u.CachedInputTokens,
			CacheWriteTokens: u.CacheWriteInputTokens,
		},
		OutputTokens: u.OutputTokens,
		OutputTokensDetails: &completedOutputTokensDetails{
			ReasoningTokens: u.ReasoningOutputTokens,
		},
		TotalTokens: u.TotalTokens,
	}

	return mapUsage(raw)
}

func cliCompletionError(raw json.RawMessage) error {
	var response cliTurnResponse
	if json.Unmarshal(raw, &response) != nil {
		return errCLIEvent
	}

	if response.Turn.Status == "completed" {
		return nil
	}

	if response.Turn.Error != nil && response.Turn.Error.Message != "" {
		message := response.Turn.Error.Message
		classified := codexResponseFailedError(message)
		if _, ok := errors.AsType[*PolicyRejectionError](
			classified,
		); ok || IsContextWindowMessage(message) ||
			IsUnsupportedModelMessage(message) {
			return classified
		}

		return cliFailure(http.StatusBadGateway, message)
	}

	return errCLITurnLost
}

func (s *cliStream) complete(writer provider.EventWriter) (provider.Result, error) {
	s.result.ReasoningSignaled = s.parser.reasoningSignaled
	s.result.ReasoningVisible = s.parser.reasoningVisible
	if s.parser.reasoningTextDeltaSeen || s.parser.reasoningSummaryDeltaSeen {
		var end render.ReasoningFinished
		if err := writer.WriteEvent(end); err != nil {
			slog.Warn("adapter.codex.cli.reasoning_end_failed", "err", err)

			return provider.Result{}, fmt.Errorf("end Codex reasoning: %w", err)
		}
	}

	if err := writer.Flush(); err != nil {
		slog.Warn("adapter.codex.cli.flush_failed", "err", err)

		return provider.Result{}, fmt.Errorf("flush Codex prediction: %w", err)
	}

	return s.result, nil
}
