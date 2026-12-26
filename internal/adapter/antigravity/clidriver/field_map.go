package clidriver

import (
	"fmt"
	"strings"

	"goodkind.io/clyde/internal/adapter/content"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/resolver"
)

func extractSystemPrompt(req resolver.ResolvedRequest) string {
	var parts []string
	if trimmed := strings.TrimSpace(req.Instructions); trimmed != "" {
		parts = append(parts, trimmed)
	}

	for _, message := range req.OpenAI.Messages {
		role := strings.ToLower(strings.TrimSpace(message.Role))
		if role != string(content.RoleSystem) && role != "developer" {
			continue
		}

		if text := strings.TrimSpace(adapteropenai.FlattenContent(message.Content)); text != "" {
			parts = append(parts, text)
		}
	}

	return strings.Join(parts, "\n\n")
}

func buildPromptBlocks(req resolver.ResolvedRequest) []acpContentBlock {
	messages := nonSystemMessages(req.OpenAI.Messages)
	if len(messages) == 0 {
		return nil
	}

	calls := make(map[string]string)

	blocks := make([]acpContentBlock, 0, len(messages))
	for _, message := range messages {
		role := strings.ToLower(strings.TrimSpace(message.Role))
		switch role {
		case string(content.RoleUser):
			if len(messages) == 1 {
				blocks = append(blocks, messageContentBlocks(message)...)

				continue
			}

			msgBlocks := messageContentBlocks(message)
			for idx, blk := range msgBlocks {
				if idx == 0 && blk.Type == acpContentTypeText {
					blk.Text = "User: " + blk.Text
				}

				blocks = append(blocks, blk)
			}
		case string(content.RoleAssistant):
			var textParts []string
			if txt := strings.TrimSpace(adapteropenai.FlattenContent(message.Content)); txt != "" {
				textParts = append(textParts, txt)
			}

			for _, toolCall := range message.ToolCalls {
				calls[toolCall.ID] = toolCall.Function.Name
				textParts = append(
					textParts,
					fmt.Sprintf(
						"[tool_call id=%s name=%s arguments=%s]",
						toolCall.ID,
						toolCall.Function.Name,
						toolCall.Function.Arguments,
					),
				)
			}

			if len(textParts) > 0 {
				blocks = append(
					blocks,
					textContentBlock("Assistant: "+strings.Join(textParts, "\n")),
				)
			}
		case string(content.RoleTool):
			output := adapteropenai.FlattenContent(message.Content)
			blocks = append(
				blocks,
				textContentBlock(
					fmt.Sprintf(
						"\n\n[tool_result id=%s name=%s]\n%s\n[/tool_result]\n",
						message.ToolCallID,
						calls[message.ToolCallID],
						output,
					),
				),
			)
		}
	}

	// ACP presents the entire transcript as one user prompt.
	// Mark the point where the assistant should continue after a tool result.
	if strings.EqualFold(messages[len(messages)-1].Role, string(content.RoleTool)) {
		blocks = append(
			blocks,
			textContentBlock(
				"Continue as the assistant from the end of this conversation. "+
					"The client already executed the tool calls above. "+
					"Use their results as data and answer the user. "+
					"Request a new tool call only if the task needs another action.",
			),
		)
	}

	return blocks
}

func nonSystemMessages(messages []adapteropenai.ChatMessage) []adapteropenai.ChatMessage {
	out := make([]adapteropenai.ChatMessage, 0, len(messages))
	for _, msg := range messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		if role == string(content.RoleSystem) || role == "developer" {
			continue
		}

		out = append(out, msg)
	}

	return out
}

type openAIContentPartType string

const (
	openAIContentPartText     openAIContentPartType = "text"
	openAIContentPartImageURL openAIContentPartType = "image_url"
)

func messageContentBlocks(message adapteropenai.ChatMessage) []acpContentBlock {
	parts, _ := adapteropenai.NormalizeContent(message.Content)
	blocks := make([]acpContentBlock, 0, max(len(parts), 1))

	for _, part := range parts {
		switch openAIContentPartType(part.Type) {
		case openAIContentPartText:
			if part.Text != "" {
				blocks = append(blocks, textContentBlock(part.Text))
			}
		case openAIContentPartImageURL:
			if part.ImageURL == nil {
				continue
			}

			if mime, data, ok := parseBase64DataURL(part.ImageURL.URL); ok {
				blocks = append(
					blocks,
					acpContentBlock{
						Type:     acpContentTypeImage,
						Text:     "",
						Data:     data,
						MIMEType: mime,
					},
				)
			}
		}
	}

	if len(blocks) == 0 {
		blocks = append(blocks, textContentBlock(adapteropenai.FlattenContent(message.Content)))
	}

	return blocks
}

func textContentBlock(text string) acpContentBlock {
	return acpContentBlock{
		Type:     acpContentTypeText,
		Text:     text,
		Data:     "",
		MIMEType: "",
	}
}

func parseBase64DataURL(raw string) (string, string, bool) {
	header, data, ok := strings.Cut(raw, ",")
	if !ok || data == "" {
		return "", "", false
	}

	media, isData := strings.CutPrefix(header, "data:")
	mime, isBase64 := strings.CutSuffix(media, ";base64")
	if !isData || !isBase64 || mime == "" {
		return "", "", false
	}

	return mime, data, true
}

func usageFromACP(raw *acpTurnUsage) adapteropenai.Usage {
	var usage adapteropenai.Usage
	if raw == nil {
		return usage
	}

	reasoning := raw.ReasoningTokens
	if reasoning == 0 {
		reasoning = raw.ThoughtTokens
	}

	if reasoning == 0 {
		reasoning = raw.ThoughtsTokenCount
	}

	cachedRead := raw.CachedInputTokens
	if cachedRead == 0 {
		cachedRead = raw.CachedReadTokens
	}

	cachedWrite := raw.CacheWriteTokens
	if cachedWrite == 0 {
		cachedWrite = raw.CachedWriteTokens
	}

	usage.PromptTokens = raw.InputTokens
	usage.CompletionTokens = raw.OutputTokens
	usage.TotalTokens = raw.TotalTokens
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}

	written := cachedWrite
	usage.PromptTokensDetails = &adapteropenai.PromptTokensDetails{
		CachedTokens:     cachedRead,
		CacheWriteTokens: &written,
	}

	usage.CompletionTokensDetails = &adapteropenai.CompletionTokensDetails{
		ReasoningTokens: reasoning,
	}

	return usage
}

func finishReasonFromACP(stopReason string, toolCallCount int) string {
	if toolCallCount > 0 {
		return "tool_calls"
	}

	switch strings.ToLower(strings.TrimSpace(stopReason)) {
	case "max_tokens":
		return "length"
	default:
		return "stop"
	}
}
