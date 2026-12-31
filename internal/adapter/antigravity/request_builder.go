package antigravity

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/render"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/slogger"
)

// InvalidRequestError identifies input that cannot be represented by Gemini.
type InvalidRequestError struct{ Message string }

// Error returns a validation message suitable for the requesting client.
//
// The message states the rejection reason without echoing prompt payloads.
//
// Results:
//   - message: plain validation text stored on InvalidRequestError.
func (e *InvalidRequestError) Error() string { return e.Message }

func invalid(message string) error { return &InvalidRequestError{Message: message} }

type messageRole string

const (
	roleAssistant messageRole = "assistant"
	roleDeveloper messageRole = "developer"
	roleSystem    messageRole = "system"
	roleTool      messageRole = "tool"
	roleUser      messageRole = "user"
	roleModel     messageRole = "model"
)

const (
	skipThoughtSignatureValidator = "skip_thought_signature_validator"
	maxGeminiFunctionDeclarations = 800
)

type contentPartType string

const (
	contentPartText     contentPartType = "text"
	contentPartImageURL contentPartType = "image_url"
	contentPartFile     contentPartType = "file"
	functionToolType                    = "function"
)

func textPart(value string) part {
	var item part
	item.Text = &value

	return item
}

func thoughtPart(value string) part {
	var item part
	item.Text = &value
	item.Thought = true

	return item
}

// BuildGenerateContent builds a Gemini request from a resolved chat request.
//
// It preserves tool call identities and maps catalog thinking controls.
//
// Results:
//   - request: GenerateContentRequest with system, contents, tools, and config.
//   - error: InvalidRequestError for unsupported roles, images, or tool calls.
func BuildGenerateContent(
	request resolver.ResolvedRequest,
	includeThoughts bool,
) (GenerateContentRequest, error) {
	body, _, err := buildGenerateContent(context.Background(), request, includeThoughts)

	return body, err
}

func buildGenerateContent(
	ctx context.Context,
	request resolver.ResolvedRequest,
	includeThoughts bool,
) (GenerateContentRequest, string, error) {
	var result GenerateContentRequest
	if strings.TrimSpace(request.Model) == "" {
		return result, "", invalid("Antigravity requires a model name")
	}

	var system content
	if request.Instructions != "" {
		system.Parts = append(system.Parts, textPart(request.Instructions))
	}

	calls := make(map[string]string)
	visionDisabled := request.VisionCapability != nil && !*request.VisionCapability

	var batch responseCallBatch
	messages := request.OpenAI.Messages

	for index, message := range messages {
		if message.SearchHistory != nil {
			if err := result.appendSearchHistory(message); err != nil {
				return GenerateContentRequest{}, "", err
			}

			continue
		}

		if result.appendAgentHistory(&request, index) {
			batch.base = ""

			continue
		}

		if shouldSkipResponsesToolTurnReasoning(request.Responses != nil, messages, index) {
			continue
		}

		item, err := mapMessage(message, calls, visionDisabled)
		if err != nil {
			return GenerateContentRequest{}, "", err
		}

		if request.Responses != nil && batch.mergeCalls(result.Contents, &item) {
			continue
		}

		if index > 0 && restoreSignedReply(&messages[index-1], &messages[index], &item) {
			result.Contents[len(result.Contents)-1] = item

			continue
		}

		if messageRole(message.Role) == roleTool && result.mergeToolResult(item) {
			continue
		}

		if item.Role == roleDeveloper && len(result.Contents) > 0 {
			result.Contents = append(result.Contents, item)

			continue
		}

		switch messageRole(message.Role) {
		case roleSystem, roleDeveloper:
			system.Parts = append(system.Parts, item.Parts...)
		case roleAssistant, roleTool, roleUser, roleModel:
			result.Contents = append(result.Contents, item)
		}
	}

	result.Contents = dropTrailingModelTurns(ctx, request, result.Contents)

	if err := restoreMixedSearches(messages, result.Contents); err != nil {
		return GenerateContentRequest{}, "", err
	}

	reportMissingSearches(ctx, messages, result.Contents)
	ensureFunctionCallSignatures(result.Contents)

	result.setSystemInstruction(system, request.OpenAI.ParallelTools)

	return finishGeneration(result, request, includeThoughts)
}

func finishGeneration(
	result GenerateContentRequest,
	request resolver.ResolvedRequest,
	includeThoughts bool,
) (GenerateContentRequest, string, error) {
	tools, syntheticWebSearch, err := buildRequestTools(request.OpenAI)
	if err != nil {
		return GenerateContentRequest{}, "", err
	}

	result.Tools = tools

	choice, err := mapChoice(request.OpenAI.ToolChoice)
	if err != nil {
		return GenerateContentRequest{}, "", err
	}

	result.ToolConfig = choice
	options, err := mapGeneration(request, includeThoughts)
	if err != nil {
		return GenerateContentRequest{}, "", err
	}

	result.GenerationConfig = options

	return result, syntheticWebSearch, nil
}

func (body *GenerateContentRequest) appendAgentHistory(
	request *resolver.ResolvedRequest,
	index int,
) bool {
	if delivery := request.OpenAI.Messages[index].Agent; delivery != nil {
		body.appendDelivery(delivery)

		return true
	}

	report, ok := request.Agents.Notifications[index]
	if ok {
		body.appendAgentMessage(report)
	}

	return ok
}

func (body *GenerateContentRequest) setSystemInstruction(system content, parallelTools *bool) {
	if parallelTools != nil && !*parallelTools {
		system.Parts = append(
			system.Parts,
			textPart(
				"Call at most one function per turn. Do not emit multiple tool calls in parallel.",
			),
		)
	}

	if len(system.Parts) > 0 {
		system.Role = roleUser
		body.SystemInstruction = &system
	}
}

func (body *GenerateContentRequest) mergeToolResult(item content) bool {
	if len(body.Contents) == 0 {
		return false
	}

	previous := &body.Contents[len(body.Contents)-1]
	if !isToolResponseContent(*previous) {
		return false
	}

	previous.Parts = append(previous.Parts, item.Parts...)

	return true
}

// Responses projects each call into a separate message. Gemini expects one
// group of calls followed by their results, even if a result arrived early.
type responseCallBatch struct {
	base  string
	index int
}

func (batch *responseCallBatch) mergeCalls(history []content, item *content) bool {
	if len(item.Parts) == 1 && item.Parts[0].FunctionCall != nil {
		base := openai.ResponsesCallBase(item.Parts[0].FunctionCall.ID)
		if base != "" && base == batch.base {
			calls := &history[batch.index]
			calls.Parts = append(calls.Parts, item.Parts[0])

			return true
		}

		batch.base = base
		batch.index = len(history)

		return false
	}

	if len(item.Parts) == 0 || item.Parts[0].FunctionResponse == nil ||
		openai.ResponsesCallBase(item.Parts[0].FunctionResponse.ID) != batch.base {
		batch.base = ""
	}

	return false
}

func buildRequestTools(request openai.ChatRequest) ([]tool, string, error) {
	var functions []declaration

	for _, input := range request.Tools {
		if input.Type != functionToolType || input.Function.Name == "" {
			return nil, "", invalid("Gemini requires named function tools")
		}

		functions = append(
			functions,
			declaration{
				Name:        input.Function.Name,
				Description: input.Function.Description,
				Parameters:  convertJSONSchemaToOpenAPI(input.Function.Parameters),
			},
		)
	}

	if request.WebSearch == nil {
		if len(functions) == 0 {
			return nil, "", nil
		}

		if len(functions) > maxGeminiFunctionDeclarations {
			return nil, "", invalid(
				fmt.Sprintf("number of tools exceeds %d", maxGeminiFunctionDeclarations),
			)
		}

		return []tool{{FunctionDeclarations: functions, GoogleSearch: nil}}, "", nil
	}

	if len(functions) == 0 {
		return []tool{{FunctionDeclarations: nil, GoogleSearch: newGoogleSearchTool()}}, "", nil
	}

	syntheticWebSearch := pickSyntheticWebSearchName(functions)
	functions = append(functions, syntheticWebSearchDeclaration(syntheticWebSearch))
	if len(functions) > maxGeminiFunctionDeclarations {
		return nil, "", invalid(
			fmt.Sprintf("number of tools exceeds %d", maxGeminiFunctionDeclarations),
		)
	}

	return []tool{{FunctionDeclarations: functions, GoogleSearch: nil}}, syntheticWebSearch, nil
}

func mapMessage(
	message openai.ChatMessage,
	calls map[string]string,
	visionDisabled bool,
) (content, error) {
	role := messageRole(message.Role)
	if role == roleTool {
		return mapToolMessage(message, calls, visionDisabled)
	}

	result := content{Role: role, Parts: nil}
	switch role {
	case roleAssistant:
		result.Role = roleModel
	case roleUser, roleSystem, roleDeveloper:
	case roleTool, roleModel:
		fallthrough
	default:
		return content{}, invalid("unsupported chat message role")
	}

	signatures := make(map[string]string)
	replayedContent := false
	if role == roleAssistant {
		replayedContent = appendReplayParts(&result, message, signatures)
	}

	items, _ := openai.NormalizeContent(message.Content)
	if replayedContent {
		items = nil
	}

	for _, item := range items {
		switch contentPartType(item.Type) {
		case contentPartFile:
			if role != roleUser || item.File == nil {
				return content{}, invalid("a file requires a user message")
			}

			media, data, ok := item.File.Inline()
			if !ok {
				return content{}, invalid("supply inline file data")
			}

			result.Parts = append(
				result.Parts,
				inlineDataPart(&inlineData{
					MIMEType: media,
					Data:     data,
				}),
			)
		case contentPartText:
			result.Parts = append(result.Parts, textPart(item.Text))
		case contentPartImageURL:
			if item.ImageURL == nil || role != roleUser {
				return content{}, invalid("Gemini image parts require a user image URL")
			}

			image, err := imageData(item.ImageURL.URL)
			if err != nil {
				return content{}, err
			}

			var imagePart part
			imagePart.InlineData = image
			result.Parts = append(result.Parts, imagePart)
		default:
			return content{}, invalid("unsupported Gemini content part")
		}
	}

	for _, call := range message.ToolCalls {
		args := bytes.TrimSpace([]byte(call.Function.Arguments))
		if len(args) == 0 {
			args = []byte("{}")
		}

		if role != roleAssistant || call.Function.Name == "" || call.ID == "" ||
			args[0] != '{' ||
			!json.Valid(args) {
			return content{}, invalid(
				"assistant tool calls require an id, a function name, and JSON object arguments",
			)
		}

		calls[call.ID] = call.Function.Name
		result.Parts = append(
			result.Parts,
			part{
				Text:             nil,
				Thought:          false,
				InlineData:       nil,
				FunctionCall:     &functionCall{Name: call.Function.Name, ID: call.ID, Args: args},
				FunctionResponse: nil,
				ThoughtSignature: signatures[call.ID],
			},
		)
	}

	return result, nil
}

func mapToolMessage(
	message openai.ChatMessage,
	calls map[string]string,
	visionDisabled bool,
) (content, error) {
	name, ok := calls[message.ToolCallID]
	if !ok {
		return content{}, invalid("tool response does not match a previous tool call")
	}

	parts, kind := openai.NormalizeContent(message.Content)
	if kind != openai.ContentKindParts {
		output := functionOutput{Output: openai.FlattenContent(message.Content)}
		response := functionResponse{
			Name:     name,
			ID:       message.ToolCallID,
			Response: output,
			Parts:    nil,
		}

		return content{
			Role:  roleModel,
			Parts: []part{functionResponsePart(&response)},
		}, nil
	}

	var textBuilder strings.Builder
	var imageParts []functionResponseMediaPart

	for _, item := range parts {
		switch contentPartType(item.Type) {
		case contentPartFile:
			return content{}, invalid("a file requires a user message")
		case contentPartText:
			textBuilder.WriteString(item.Text)
		case contentPartImageURL:
			if visionDisabled || item.ImageURL == nil {
				slog.Warn(
					"adapter.antigravity.tool_image_fallback",
					"concern",
					"adapter.providers.antigravity",
					"reason",
					"vision_disabled",
					"tool_name",
					name,
				)
				textBuilder.WriteString("[image]")

				continue
			}

			image, err := imageData(item.ImageURL.URL)
			if err != nil {
				slog.Warn(
					"adapter.antigravity.tool_image_fallback",
					"concern",
					"adapter.providers.antigravity",
					"reason",
					"invalid_image_url",
					"tool_name",
					name,
					"err",
					err,
				)
				textBuilder.WriteString("[image]")

				continue
			}

			imageParts = append(imageParts, functionResponseMediaPart{InlineData: image})
		default:
			textBuilder.WriteString("[" + item.Type + "]")
		}
	}

	response := functionResponse{
		ID:       message.ToolCallID,
		Name:     name,
		Response: functionOutput{Output: textBuilder.String()},
		Parts:    imageParts,
	}

	return content{
		Role:  roleModel,
		Parts: []part{functionResponsePart(&response)},
	}, nil
}

func functionResponsePart(response *functionResponse) part {
	return part{
		Text:             nil,
		Thought:          false,
		InlineData:       nil,
		FunctionCall:     nil,
		FunctionResponse: response,
		ThoughtSignature: "",
	}
}

func inlineDataPart(image *inlineData) part {
	return part{
		Text:             nil,
		Thought:          false,
		InlineData:       image,
		FunctionCall:     nil,
		FunctionResponse: nil,
		ThoughtSignature: "",
	}
}

// dropTrailingModelTurns removes trailing model turns that do not contain a
// functionCall when at least one non-model turn precedes them. Clients such as
// Codex and Cursor can resume an interrupted streamed turn by sending a
// completed reasoning item or visible assistant text prefix as the final input
// item, which Gemini rejects with HTTP 400 ("Requests ending with a model turn
// are not supported.").
func dropTrailingModelTurns(
	ctx context.Context,
	request resolver.ResolvedRequest,
	contents []content,
) []content {
	droppedTurns := 0
	partCount := 0
	textBytes := 0

	for len(contents) >= 2 {
		last := contents[len(contents)-1]
		if last.Role != roleModel || contentHasFunctionCall(last) || isToolResponseContent(last) {
			break
		}

		if !hasNonModelTurn(contents[:len(contents)-1]) {
			break
		}

		droppedTurns++
		partCount += len(last.Parts)

		for _, item := range last.Parts {
			if item.Text != nil {
				textBytes += len(*item.Text)
			}
		}

		contents = contents[:len(contents)-1]
	}

	if droppedTurns > 0 {
		const trailingDropLogAttrCount = 7

		corrAttrs := request.Correlation.Attrs()
		attrs := make([]slog.Attr, 0, trailingDropLogAttrCount+len(corrAttrs))
		attrs = append(
			attrs,
			slog.String("component", "adapter"),
			slog.String("concern", slogger.ConcernAdapterProviderAntigravity),
			slog.String("model", request.Model),
			slog.String("request_id", request.RequestID),
			slog.Int("dropped_turns", droppedTurns),
			slog.Int("part_count", partCount),
			slog.Int("text_bytes", textBytes),
		)
		attrs = append(attrs, corrAttrs...)
		slog.Default().LogAttrs(
			ctx,
			slog.LevelInfo,
			"adapter.antigravity.trailing_model_turn.dropped",
			attrs...,
		)
	}

	return contents
}

func contentHasFunctionCall(entry content) bool {
	for _, item := range entry.Parts {
		if item.FunctionCall != nil {
			return true
		}
	}

	return false
}

func hasNonModelTurn(contents []content) bool {
	for _, entry := range contents {
		if entry.Role != roleModel {
			return true
		}
	}

	return false
}

// ensureFunctionCallSignatures populates Google's documented validator-bypass
// sentinel on the first functionCall part of each model turn when
// no real thoughtSignature was saved (such as after a cross-provider switch or
// thread fork). Subsequent parallel calls in the same model turn keep their
// existing signature value (empty unless Gemini explicitly supplied one).
func ensureFunctionCallSignatures(contents []content) {
	seenFunctionCallInTurn := false

	for contentIndex := range contents {
		if contents[contentIndex].Role != roleModel ||
			isToolResponseContent(contents[contentIndex]) {
			seenFunctionCallInTurn = false

			continue
		}

		for partIndex := range contents[contentIndex].Parts {
			if contents[contentIndex].Parts[partIndex].FunctionCall == nil {
				continue
			}

			if !seenFunctionCallInTurn {
				seenFunctionCallInTurn = true
				if contents[contentIndex].Parts[partIndex].ThoughtSignature == "" {
					contents[contentIndex].Parts[partIndex].ThoughtSignature = skipThoughtSignatureValidator
				}
			}
		}
	}
}

func appendReplayParts(
	result *content,
	message openai.ChatMessage,
	signatures map[string]string,
) bool {
	replayedContent := false
	hasToolCalls := len(message.ToolCalls) > 0

	for _, saved := range message.ReplayParts {
		switch saved.Kind {
		case render.SyntheticKindText:
			replayedContent = true
			if saved.Body != "" {
				result.Parts = append(result.Parts, textPart(saved.Body))
			}
		case render.SyntheticKindThinking:
			replayedContent = true
			if saved.Body != "" && !hasToolCalls {
				if saved.Origin == render.OriginAntigravity {
					result.Parts = append(result.Parts, thoughtPart(saved.Body))
				} else {
					result.Parts = append(result.Parts, textPart(saved.Body))
				}
			}
		case render.SyntheticToolSignature:
			if saved.Origin == render.OriginAntigravity && saved.Ref != "" {
				signatures[saved.Ref] = saved.Signature
			}
		case render.SyntheticThoughtSignature:
			if saved.Origin == render.OriginAntigravity && saved.Signature != "" {
				attachThoughtSignature(result, saved.Signature)
			}
		case render.SyntheticKindNotice, render.SyntheticRedactedThinking:
			replayedContent = true
		}
	}

	if replayedContent {
		return true
	}

	if hasToolCalls {
		return false
	}

	reasoning := cmp.Or(message.ReasoningContent, message.Reasoning)
	if reasoning != "" {
		if len(result.Parts) == 1 && result.Parts[0].ThoughtSignature != "" {
			result.Parts = append([]part{thoughtPart(reasoning)}, result.Parts...)
		} else {
			result.Parts = append(result.Parts, textPart(reasoning))
		}
	}

	return false
}

// Responses clients split a Gemini tool-call turn into separate reasoning,
// optional assistant text, and function_call items. Match appendReplayParts by
// omitting unsigned reasoning-only items that precede signed Antigravity tool
// calls in the same assistant turn so prior thoughts are not replayed as plain
// text while preserving foreign-provider reasoning before unsigned tool calls.
func shouldSkipResponsesToolTurnReasoning(
	isResponses bool,
	messages []openai.ChatMessage,
	index int,
) bool {
	if !isResponses || !isUnsignedReasoningOnly(messages[index]) {
		return false
	}

	for next := index + 1; next < len(messages); next++ {
		candidate := messages[next]
		if messageRole(candidate.Role) != roleAssistant {
			return false
		}

		if len(candidate.ToolCalls) > 0 {
			return hasAntigravityToolSignature(candidate)
		}

		if isUnsignedReasoningOnly(candidate) {
			continue
		}

		if len(candidate.ReplayParts) > 0 {
			return false
		}
	}

	return false
}

func hasAntigravityToolSignature(message openai.ChatMessage) bool {
	for _, saved := range message.ReplayParts {
		if saved.Kind == render.SyntheticToolSignature &&
			saved.Origin == render.OriginAntigravity &&
			saved.Signature != "" {
			return true
		}
	}

	return false
}

func isUnsignedReasoningOnly(message openai.ChatMessage) bool {
	return messageRole(message.Role) == roleAssistant &&
		len(message.Content) == 0 &&
		len(message.ToolCalls) == 0 &&
		len(message.ReplayParts) == 0 &&
		cmp.Or(message.ReasoningContent, message.Reasoning) != ""
}

// Responses clients can return the signature in a reasoning item immediately
// before the assistant reply. Only combine this pair within a single turn.
func restoreSignedReply(reasoning, reply *openai.ChatMessage, item *content) bool {
	if messageRole(reasoning.Role) != roleAssistant || len(reasoning.ReplayParts) != 1 ||
		len(reasoning.Content) != 0 || len(reasoning.ToolCalls) != 0 {
		return false
	}

	saved := reasoning.ReplayParts[0]
	if saved.Kind != render.SyntheticThoughtSignature || saved.Origin != render.OriginAntigravity ||
		saved.Signature == "" {
		return false
	}

	if item.Role != roleModel || len(reply.ReplayParts) != 0 {
		return false
	}

	if text, plain := reply.PlainContentText(); !plain || text == "" {
		return false
	}

	attachThoughtSignature(item, saved.Signature)

	if summary := cmp.Or(reasoning.ReasoningContent, reasoning.Reasoning); summary != "" {
		item.Parts = append([]part{thoughtPart(summary)}, item.Parts...)
	}

	return true
}

// attachThoughtSignature places signature on the most recent non-thought text
// part when available, matching native Antigravity replay. When no such text
// part exists, it falls back to a standalone signature part.
func attachThoughtSignature(result *content, signature string) {
	for idx := len(result.Parts) - 1; idx >= 0; idx-- {
		item := &result.Parts[idx]
		if item.Text != nil && !item.Thought && item.ThoughtSignature == "" {
			item.ThoughtSignature = signature

			return
		}
	}

	result.Parts = append(
		result.Parts,
		part{
			Text:             nil,
			Thought:          false,
			InlineData:       nil,
			FunctionCall:     nil,
			FunctionResponse: nil,
			ThoughtSignature: signature,
		},
	)
}

func imageData(raw string) (*inlineData, error) {
	header, data, ok := strings.Cut(raw, ",")
	media, isData := strings.CutPrefix(header, "data:")
	mime, encoded := strings.CutSuffix(media, ";base64")
	if !ok || !isData || !encoded || !strings.HasPrefix(mime, "image/") || data == "" {
		return nil, invalid("Gemini image URLs must contain base64 image data")
	}

	return &inlineData{MIMEType: mime, Data: data}, nil
}
