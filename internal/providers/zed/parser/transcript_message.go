package parser

import (
	"encoding/json"
	"strings"

	"goodkind.io/clyde/internal/conversation"
	zedstore "goodkind.io/clyde/internal/providers/zed/store"
	"goodkind.io/clyde/internal/transcript"
)

func transcriptMessage(
	thread zedstore.ThreadDocument,
	message zedstore.ThreadMessage,
	opts conversation.LoadOptions,
) (transcript.Message, bool) {
	defer transcript.ContainMappingPanic()
	switch message.Kind {
	case zedstore.ThreadMessageKindUser:
		if message.User == nil {
			return emptyMessage(), false
		}

		text := userMessageText(message.User)
		if strings.TrimSpace(text) == "" {
			return emptyMessage(), false
		}

		return transcript.Message{
			UUID:              message.User.ID,
			ParentUUID:        "",
			LogicalParentUUID: "",
			Role:              "user",
			Visibility:        transcript.MessageVisibilityVisible,
			Compaction:        nil,
			Timestamp:         thread.UpdatedAt,
			Text:              text,
			Thinking:          "",
			HasTools:          false,
			Tools:             nil,
			Attachments:       nil,
			TextParts:         nil,
		}, true
	case zedstore.ThreadMessageKindAgent:
		if message.Agent == nil {
			return emptyMessage(), false
		}

		text, thinking, tools := agentMessageParts(message.Agent, opts.IncludeToolOutputs)
		if text == "" && thinking == "" && len(tools) == 0 {
			return emptyMessage(), false
		}

		return transcript.Message{
			UUID:              "",
			ParentUUID:        "",
			LogicalParentUUID: "",
			Role:              "assistant",
			Visibility:        transcript.MessageVisibilityVisible,
			Compaction:        nil,
			Timestamp:         thread.UpdatedAt,
			Text:              text,
			Thinking:          thinking,
			HasTools:          len(tools) > 0,
			Tools:             tools,
			Attachments:       nil,
			TextParts:         nil,
		}, true
	case zedstore.ThreadMessageKindResume:
		return transcript.Message{
			UUID:              "",
			ParentUUID:        "",
			LogicalParentUUID: "",
			Role:              "user",
			Visibility:        transcript.MessageVisibilityVisible,
			Compaction:        nil,
			Timestamp:         thread.UpdatedAt,
			Text:              "Resume the conversation from the last turn.",
			Thinking:          "",
			HasTools:          false,
			Tools:             nil,
			Attachments:       nil,
			TextParts:         nil,
		}, true
	case zedstore.ThreadMessageKindCompaction:
		if !opts.IncludeSystemMessages || message.Compaction == nil {
			return emptyMessage(), false
		}

		compaction, text := compactionMetadata(message.Compaction)
		if compaction == nil || strings.TrimSpace(text) == "" {
			return emptyMessage(), false
		}

		return transcript.Message{
			UUID:              "",
			ParentUUID:        "",
			LogicalParentUUID: "",
			Role:              "system",
			Visibility:        transcript.MessageVisibilityTranscriptOnly,
			Compaction:        compaction,
			Timestamp:         thread.UpdatedAt,
			Text:              text,
			Thinking:          "",
			HasTools:          false,
			Tools:             nil,
			Attachments:       nil,
			TextParts:         nil,
		}, true
	default:
		return emptyMessage(), false
	}
}

func userMessageText(message *zedstore.UserMessage) string {
	parts := make([]string, 0, len(message.Content))
	for _, part := range message.Content {
		switch part.Kind {
		case zedstore.UserContentKindText:
			if strings.TrimSpace(part.Text) != "" {
				parts = append(parts, part.Text)
			}
		case zedstore.UserContentKindMention:
			if part.Mention == nil {
				continue
			}

			if strings.TrimSpace(part.Mention.Content) != "" {
				parts = append(parts, part.Mention.Content)
			} else if strings.TrimSpace(part.Mention.URI) != "" {
				parts = append(parts, part.Mention.URI)
			}
		}
	}

	return strings.Join(parts, "\n")
}

func agentMessageParts(
	message *zedstore.AgentMessage,
	includeToolOutputs bool,
) (string, string, []transcript.ToolCall) {
	textParts := make([]string, 0, len(message.Content))
	thinkingParts := make([]string, 0, len(message.Content))
	tools := make([]transcript.ToolCall, 0)

	for _, part := range message.Content {
		switch part.Kind {
		case zedstore.AgentContentKindText:
			if strings.TrimSpace(part.Text) != "" {
				textParts = append(textParts, part.Text)
			}
		case zedstore.AgentContentKindThinking, zedstore.AgentContentKindRedactedThinking:
			if strings.TrimSpace(part.Text) != "" {
				thinkingParts = append(thinkingParts, part.Text)
			}
		case zedstore.AgentContentKindToolUse:
			if part.ToolUse == nil {
				continue
			}

			output, isError := "", false
			if includeToolOutputs {
				output, isError = zedToolResultOutput(message.ToolResults[part.ToolUse.ID])
			}

			input := transcript.ToolInputJSON{Raw: append([]byte(nil), part.ToolUse.Input...)}
			display, displayLang := toolDisplayText(part.ToolUse.Name, input)
			tools = append(
				tools,
				transcript.ToolCall{
					ID:               part.ToolUse.ID,
					Name:             part.ToolUse.Name,
					Input:            input,
					Display:          display,
					DisplayLang:      displayLang,
					Output:           output,
					IsError:          isError,
					Attachments:      nil,
					Timestamp:        nil,
					TimestampUnknown: false,
				},
			)
		}
	}

	return strings.Join(textParts, "\n"), strings.Join(thinkingParts, "\n"), tools
}

func zedToolResultOutput(result zedstore.ToolResult) (string, bool) {
	textParts := make([]string, 0, len(result.Content))
	for _, part := range result.Content {
		var text string
		if err := json.Unmarshal(part, &text); err == nil {
			if strings.TrimSpace(text) == "" {
				continue
			}

			textParts = append(textParts, text)

			continue
		}

		trimmedPart := strings.TrimSpace(string(part))
		if trimmedPart != "" && trimmedPart != "null" {
			textParts = append(textParts, trimmedPart)
		}
	}

	if outputText := zedToolResultFallbackOutput(result.Output); outputText != "" {
		textParts = append(textParts, outputText)
	}

	if len(textParts) > 0 {
		return strings.Join(textParts, "\n"), result.IsError
	}

	return "", result.IsError
}

func zedToolResultFallbackOutput(raw json.RawMessage) string {
	trimmedOutput := strings.TrimSpace(string(raw))
	if trimmedOutput == "" || trimmedOutput == "null" {
		return ""
	}

	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if strings.TrimSpace(text) == "" {
			return ""
		}

		return text
	}

	return trimmedOutput
}

func compactionMetadata(
	message *zedstore.CompactionMessage,
) (*transcript.CompactionMetadata, string) {
	switch message.Kind {
	case zedstore.CompactionMessageKindSummary:
		summary := strings.TrimSpace(message.Summary)
		if summary == "" {
			return nil, ""
		}

		return &transcript.CompactionMetadata{
			Kind:                      transcript.CompactionKindSummary,
			Trigger:                   transcript.CompactionTriggerUnknown,
			PreTokens:                 0,
			PostTokens:                0,
			TokensSaved:               0,
			MessagesSummarized:        0,
			ReplacementHistoryCount:   0,
			HeadUUID:                  "",
			AnchorUUID:                "",
			TailUUID:                  "",
			ContextItems:              nil,
			UserContext:               "",
			Direction:                 "",
			PreCompactDiscoveredTools: nil,
			CompactedToolIDs:          nil,
			ClearedAttachmentUUIDs:    nil,
			RawCompactMetadata:        nil,
			RawMicrocompactMetadata:   nil,
			RawSummarizeMetadata:      nil,
		}, summary
	case zedstore.CompactionMessageKindProviderNative:
		raw, err := json.Marshal(message.Items)
		if err != nil {
			raw = nil
		}

		text := "Zed recorded a conversation compaction."
		if provider := strings.TrimSpace(message.Provider); provider != "" {
			text = "Zed recorded a conversation compaction for " + provider + "."
		}

		return &transcript.CompactionMetadata{
			Kind:                      transcript.CompactionKindBoundary,
			Trigger:                   transcript.CompactionTriggerUnknown,
			PreTokens:                 0,
			PostTokens:                0,
			TokensSaved:               0,
			MessagesSummarized:        0,
			ReplacementHistoryCount:   0,
			HeadUUID:                  "",
			AnchorUUID:                "",
			TailUUID:                  "",
			ContextItems:              nil,
			UserContext:               "",
			Direction:                 "",
			PreCompactDiscoveredTools: nil,
			CompactedToolIDs:          nil,
			ClearedAttachmentUUIDs:    nil,
			RawCompactMetadata:        raw,
			RawMicrocompactMetadata:   nil,
			RawSummarizeMetadata:      nil,
		}, text
	default:
		return nil, ""
	}
}
