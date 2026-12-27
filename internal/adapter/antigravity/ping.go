package antigravity

import (
	"cmp"
	"fmt"
	"slices"
)

// keepAliveRequest preserves the cached prefix and requests one output token.
func keepAliveRequest(original CodeAssistEnvelope, sequence int64) CodeAssistEnvelope {
	ping := original
	request := &ping.Request
	var labels CodeAssistLabels
	if request.Labels != nil {
		labels = *request.Labels
	}

	base := cmp.Or(labels.RequestID, labels.TrajectoryID, request.SessionID)
	labels.RequestID = fmt.Sprintf("%s-keepalive-%d", base, sequence)
	labels.PromptCacheKeepAlive = labelBoolTrue
	request.Labels = &labels
	request.GenerationConfig.MaxOutputTokens = new(1)
	request.Contents = keepAliveContents(request.Contents)

	var metadata EnvelopeMetadata
	metadata.ConversationID = cmp.Or(labels.CascadeID, request.SessionID)
	metadata.UUID = labels.TrajectoryID
	metadata.Step = len(request.Contents)
	ping.RequestID = newRequestID(metadata)

	return ping
}

func keepAliveContents(contents []content) []content {
	for index, message := range slices.Backward(contents) {
		if message.Role != roleUser && !isToolResponseContent(message) {
			break
		}

		parts := message.Parts
		if len(parts) == 0 {
			continue
		}

		// Keep earlier parallel results and their attachments intact.
		if last := lastFunctionResponse(parts); last >= 0 {
			trimmed := *parts[last].FunctionResponse
			trimmed.Response.Output = ""
			out := slices.Clone(contents)
			out[index].Parts = append(slices.Clone(parts[:last]), functionResponsePart(&trimmed))

			return out
		}

		media := lastKeepAliveMedia(parts)
		hasText := slices.ContainsFunc(parts, hasPromptText)
		if media < 0 && !hasText {
			continue
		}

		if media >= 0 {
			remaining := slices.Concat(parts[:media], parts[media+1:])
			if hasText || lastKeepAliveMedia(remaining) >= 0 {
				out := slices.Clone(contents[:index+1])
				out[index].Parts = remaining

				return append(out, keepAlivePrompt())
			}
		}

		out := slices.Clone(contents)
		out[index] = keepAlivePrompt()

		return out
	}

	return contents
}

func lastKeepAliveMedia(parts []part) int {
	for index, item := range slices.Backward(parts) {
		if item.InlineData != nil {
			return index
		}
	}

	return -1
}

func hasPromptText(item part) bool {
	return item.Text != nil && *item.Text != ""
}

func keepAlivePrompt() content {
	return content{Role: roleUser, Parts: []part{textPart(".")}}
}

func lastFunctionResponse(parts []part) int {
	for index, item := range slices.Backward(parts) {
		if item.FunctionResponse != nil {
			return index
		}
	}

	return -1
}
