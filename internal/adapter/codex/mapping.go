package codex

import (
	"encoding/json"
	"net/http"
	"strings"

	"goodkind.io/clyde/codexwire"
	"goodkind.io/clyde/internal/adapter/content"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
)

// cliInput separates the history for a fresh thread from the new turn.
type cliInput struct {
	start   threadStartParams
	history []codexwire.InputItem
	turn    turnStartParams
	tools   declaredCustomTools
	serial  bool
}

func (p *Provider) prepareCLI(req adapterresolver.ResolvedRequest) (cliInput, error) {
	var input cliInput
	raw := req.OpenAI.Input
	if req.Responses != nil {
		raw = req.Responses.Input
	}

	// Projected messages include resolved files, namespace mappings and saved reasoning.
	if len(req.OpenAI.Messages) > 0 {
		req.OpenAI.Input = nil
	}

	prepared, err := p.Prepare(req)
	if err != nil {
		return input, err
	}

	request := prepared.Transport
	input.serial = !request.ParallelToolCalls
	input.start.Model = request.Model
	input.start.Ephemeral = true
	input.start.IsolatedDynamicTools = true
	input.start.ExperimentalRawEvents = true
	input.start.Environments = []RPCEnvironment{}
	input.start.BaseInstructions = request.Instructions
	input.start.DynamicTools, input.tools, err = cliTools(request.Tools)
	if err != nil {
		return input, err
	}

	input.turn.Model = request.Model
	input.turn.ServiceTier = request.ServiceTier
	if request.Reasoning != nil {
		input.turn.Effort = ReasoningEffort(request.Reasoning.Effort)
		input.turn.Summary = ReasoningSummary(request.Reasoning.Summary)
	}

	input.turn.OutputSchema, err = adapteropenai.ResponsesOutputSchema(request.Text)
	if err != nil {
		return input, invalidCLIInput(err.Error())
	}

	items, err := p.restoreCLIItems(raw, request.Input)
	if err != nil {
		return input, err
	}

	input.history, input.turn.Input, err = splitCLIInput(items)

	return input, err
}

// The conversation cache compares projected messages. A native checkpoint
// or encrypted reasoning item can change independently of those messages.
func (input cliInput) requiresReplay() bool {
	for index := range input.history {
		item := &input.history[index]
		if item.EncryptedContent != "" {
			return true
		}

		if item.Type != codexwire.ItemTypeMessage &&
			item.Type != codexwire.ItemTypeFunctionCall &&
			item.Type != codexwire.ItemTypeFunctionCallOutput {
			return true
		}
	}

	return false
}

func splitCLIInput(items []codexwire.InputItem) ([]codexwire.InputItem, []RPCTurnInputItem, error) {
	if len(items) == 0 {
		return nil, nil, invalidCLIInput("Codex CLI requires a prompt")
	}

	history := items
	last := items[len(items)-1]
	// A tool-only continuation already includes the caller's results in history.
	// Send an empty array to avoid inventing a user message.
	prompt := []RPCTurnInputItem{}
	if last.Role == string(content.RoleUser) {
		history = items[:len(items)-1]

		for _, part := range last.Content {
			var item RPCTurnInputItem
			switch part.Type {
			case codexwire.ContentItemInputText, codexwire.ContentItemPlainText:
				item.Type = string(contentPartTypeText)
				item.Text = part.Text
			case codexwire.ContentItemInputImage:
				item.Type = "image"
				item.URL = part.ImageURL
				item.Detail = part.Detail
			case codexwire.ContentItemInputFile, codexwire.ContentItemOutputText:
				return nil, nil, invalidCLIInput("Codex CLI expects text or image input")
			default:
				return nil, nil, invalidCLIInput("unsupported Codex CLI input")
			}

			prompt = append(prompt, item)
		}
	}

	if err := prepareCLIHistory(history); err != nil {
		return nil, nil, err
	}

	return history, prompt, nil
}

func prepareCLIHistory(items []codexwire.InputItem) error {
	pending := make(map[string]bool)

	for index := range items {
		item := &items[index]
		switch item.Type {
		case codexwire.ItemTypeFunctionCall, codexwire.ItemTypeCustomToolCall:
			if _, exists := pending[item.CallID]; item.CallID == "" || exists {
				return invalidCLIInput("tool calls require distinct identifiers")
			}

			pending[item.CallID] = true
			if item.Type == codexwire.ItemTypeCustomToolCall {
				item.Type = codexwire.ItemTypeFunctionCall
				item.Arguments = adapteropenai.MarshalCustomToolInput(item.Input)
				item.Input = ""
			}
		case codexwire.ItemTypeFunctionCallOutput, codexwire.ItemTypeCustomToolCallOutput:
			if !pending[item.CallID] {
				return invalidCLIInput("tool result requires the original call in the history")
			}

			pending[item.CallID] = false
			item.Type = codexwire.ItemTypeFunctionCallOutput
			item.Name = ""
		case codexwire.ItemTypeMessage, codexwire.ItemTypeReasoning:
			continue
		case codexwire.ItemTypeLocalShellCall:
			return invalidCLIInput("Codex CLI cannot replay local shell calls")
		}
	}

	for _, unanswered := range pending {
		if unanswered {
			return invalidCLIInput("supply a result for each tool call")
		}
	}

	return nil
}

func invalidCLIInput(message string) error {
	return cliFailure(http.StatusBadRequest, message)
}

func cliTools(specs []codexwire.ToolSpec) ([]RPCDynamicTool, declaredCustomTools, error) {
	tools := make([]RPCDynamicTool, 0, len(specs))

	declared := make(declaredCustomTools, len(specs))
	for _, spec := range specs {
		if _, duplicate := declared[spec.Name]; duplicate || spec.Name == "" {
			return nil, nil, invalidCLIInput("tools require distinct names")
		}

		declared[spec.Name] = spec.IsCustom()
		tool := RPCDynamicTool{
			Type:        string(codexwire.ToolSpecTypeFunction),
			Name:        spec.Name,
			Description: spec.Description,
			InputSchema: spec.Parameters,
		}
		if spec.IsCustom() {
			tool.InputSchema = adapteropenai.CustomToolInputSchema()
			if spec.Format != nil && spec.Format.Definition != "" {
				tool.Description += "\nFollow this grammar for the input field.\n" + spec.Format.Definition
			}
		} else if len(tool.InputSchema) == 0 {
			tool.InputSchema = json.RawMessage(
				`{"type":"object","properties":{},"additionalProperties":false}`,
			)
		}

		tools = append(tools, tool)
	}

	return tools, declared, nil
}

func (input cliInput) toolCall(
	callID string,
	name string,
	arguments json.RawMessage,
) (adapteropenai.ToolCall, error) {
	var call adapteropenai.ToolCall
	custom, declared := input.tools[name]
	if !declared || strings.TrimSpace(callID) == "" || validJSONObject(arguments) == nil {
		return call, invalidCLIInput("invalid or undeclared Codex tool call")
	}

	call.ID = callID
	call.Type = string(codexwire.ToolSpecTypeFunction)
	call.Function.Name = name
	call.Function.Arguments = string(arguments)
	if custom {
		call.Function.Arguments = adapteropenai.ExtractCustomToolInput(string(arguments))
	}

	return call, nil
}
