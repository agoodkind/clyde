package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"goodkind.io/clyde/internal/adapter/openai"
)

type legacyFunctionsKey struct{}

type legacyFunctionSelection string

const (
	legacyFunctionType                         = "function"
	toolCallsFinish                            = "tool_calls"
	legacyFunctionAuto legacyFunctionSelection = `"auto"`
	legacyFunctionNone legacyFunctionSelection = `"none"`
)

var errMultipleLegacyCalls = errors.New(
	"the legacy function_call format requires one function call",
)

// Normalize legacy function messages and preserve the caller's output format.
func normalizeFunctions(ctx context.Context, req *ChatRequest) (context.Context, error) {
	if err := translateFunctionHistory(req.Messages); err != nil {
		return ctx, err
	}

	if len(req.Functions) == 0 && len(req.FunctionCall) == 0 {
		return ctx, nil
	}

	if len(req.Tools) != 0 || len(req.ToolChoice) != 0 {
		return ctx, adapterErrInvalidRequest("use either functions or tools for this request", nil)
	}

	for _, function := range req.Functions {
		req.Tools = append(
			req.Tools,
			openai.Tool{
				Type: legacyFunctionType,
				Function: openai.ToolFunctionSchema{
					Name:        function.Name,
					Description: function.Description,
					Parameters:  function.Parameters,
					Strict:      nil,
				},
				Format: nil,
			},
		)
	}

	choice, err := legacyChoice(req.FunctionCall, req.Functions)
	if err != nil {
		return ctx, err
	}

	req.ToolChoice = choice
	req.Functions = nil
	req.FunctionCall = nil

	return context.WithValue(ctx, legacyFunctionsKey{}, true), nil
}

func legacyChoice(raw json.RawMessage, functions []openai.Function) (json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}

	switch legacyFunctionSelection(raw) {
	case legacyFunctionAuto, legacyFunctionNone:
		return raw, nil
	}

	var named struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &named) != nil || named.Name == "" {
		return nil, adapterErrInvalidRequest("invalid function_call selection", nil)
	}

	for _, function := range functions {
		if function.Name == named.Name {
			choice := struct {
				Type     string          `json:"type"`
				Function json.RawMessage `json:"function"`
			}{
				Type:     legacyFunctionType,
				Function: raw,
			}
			data, err := json.Marshal(choice)
			if err != nil {
				return nil, adapterErrInvalidRequest("encode function choice", err)
			}

			return data, nil
		}
	}

	return nil, adapterErrInvalidRequest("function_call must name a declared function", nil)
}

func translateFunctionHistory(messages []ChatMessage) error {
	var pending, name string

	for index := range messages {
		message := &messages[index]
		if call := message.FunctionCall; call != nil {
			if message.Role != "assistant" || call.Name == "" || len(message.ToolCalls) > 0 ||
				pending != "" {
				return adapterErrInvalidRequest("invalid assistant function_call", nil)
			}

			pending = fmt.Sprintf("call_legacy_%d", index)
			name = call.Name
			message.ToolCalls = []openai.ToolCall{
				{Type: legacyFunctionType, ID: pending, Index: 0, Function: *call},
			}
			message.FunctionCall = nil
		}

		if message.Role == legacyFunctionType {
			if pending == "" || message.Name != name {
				return adapterErrInvalidRequest("function result requires a matching call", nil)
			}

			message.Role = "tool"
			message.ToolCallID = pending
			message.Name = ""
			pending = ""
		}
	}

	return nil
}

func legacyFunctions(ctx context.Context) bool {
	enabled, _ := ctx.Value(legacyFunctionsKey{}).(bool)

	return enabled
}

func marshalChat(ctx context.Context, response ChatResponse) ([]byte, error) {
	if legacyFunctions(ctx) {
		for index := range response.Choices {
			choice := &response.Choices[index]
			message := &choice.Message
			if len(message.ToolCalls) > 1 {
				return nil, errMultipleLegacyCalls
			}

			if len(message.ToolCalls) == 1 {
				message.FunctionCall = &message.ToolCalls[0].Function
				message.ToolCalls = nil
			}

			if choice.FinishReason == toolCallsFinish {
				choice.FinishReason = "function_call"
			}
		}
	}

	data, err := openai.MarshalDocumentedChatResponse(response)
	if err != nil {
		slog.WarnContext(ctx, "adapter.chat.encode_failed", "err", err)

		return nil, fmt.Errorf("marshal chat: %w", err)
	}

	return data, nil
}

func legacyDelta(chunk openai.StreamChunk) error {
	for index := range chunk.Choices {
		choice := &chunk.Choices[index]
		delta := &choice.Delta
		if len(delta.ToolCalls) > 1 || len(delta.ToolCalls) == 1 && delta.ToolCalls[0].Index != 0 {
			return errMultipleLegacyCalls
		}

		if len(delta.ToolCalls) == 1 {
			delta.FunctionCall = &delta.ToolCalls[0].Function
			delta.ToolCalls = nil
		}

		if choice.FinishReason != nil && *choice.FinishReason == toolCallsFinish {
			choice.FinishReason = new("function_call")
		}
	}

	return nil
}
