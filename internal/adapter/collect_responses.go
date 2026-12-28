package adapter

import (
	"strconv"

	adaptercontent "goodkind.io/clyde/internal/adapter/content"
	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterrender "goodkind.io/clyde/internal/adapter/render"
)

func (p *responsesStreamWriter) currentReasoning() responsesStreamReasoningItem {
	return responsesStreamReasoningItem{
		itemID:           p.reasoningItemID,
		outputIndex:      p.reasoningOutputIndex,
		status:           p.reasoningStatus,
		text:             p.reasoningText.String(),
		encryptedContent: p.reasoningEncryptedContent,
	}
}

func (p *responsesStreamWriter) handleReplayMetadata(meta adapterrender.ReplayMetadata) error {
	if !p.includeEncryptedReasoning || meta.Part.Kind != adapterrender.SyntheticThoughtSignature {
		return nil
	}

	encoded := adaptercontent.EncodeEncryptedReplay(meta.Part.Origin, meta.Part.Signature)
	if encoded == "" {
		return nil
	}

	p.reasoningEncryptedContent = encoded
	if p.reasoningItemID != "" {
		return nil
	}

	p.reasoningItemID = p.startNextReasoningItem()
	p.reasoningOutputIndex = p.nextOutputIndex
	p.nextOutputIndex++
	p.reasoningStatus = adapteropenai.ResponsesOutputItemStatusInProgress

	return p.emitOutputItem(
		adapteropenai.ResponsesEventOutputItemAdded,
		p.reasoningOutputIndex,
		p.currentReasoning().outputItem(),
	)
}

func (p *responsesStreamWriter) handleWebSearchCall(event adapterrender.WebSearchCall) error {
	itemID := event.ID
	if itemID == "" {
		itemID = "ws_" + p.itemBase + "_" + strconv.Itoa(len(p.webSearchOrder))
	}

	status := adapteropenai.ResponsesOutputItemStatus(event.Status)
	if status == "" {
		status = adapteropenai.ResponsesOutputItemStatusCompleted
	}

	state, exists := p.webSearchStates[itemID]
	if !exists {
		state = &responsesStreamWebSearchState{
			itemID:      itemID,
			outputIndex: p.nextOutputIndex,
			status:      status,
			query:       event.Query,
			doneSent:    false,
		}
		p.nextOutputIndex++
		p.webSearchStates[itemID] = state
		p.webSearchOrder = append(p.webSearchOrder, itemID)

		addedItem := adapteropenai.NewResponsesWebSearchCallItem(
			state.itemID,
			adapteropenai.ResponsesOutputItemStatusInProgress,
			"",
		)
		if err := p.emitOutputItem(
			adapteropenai.ResponsesEventOutputItemAdded,
			state.outputIndex,
			addedItem,
		); err != nil {
			return err
		}
	}

	if event.Query != "" {
		state.query = event.Query
	}

	state.status = status
	if status == adapteropenai.ResponsesOutputItemStatusCompleted && !state.doneSent {
		state.doneSent = true
		doneItem := adapteropenai.NewResponsesWebSearchCallItem(state.itemID, status, state.query)

		return p.emitOutputItem(
			adapteropenai.ResponsesEventOutputItemDone,
			state.outputIndex,
			doneItem,
		)
	}

	return nil
}

// collectedReasoning starts a new item for each reasoning segment.
type collectedReasoning struct {
	index    int
	count    int
	finished bool
}

func (r *collectedReasoning) finish() {
	if r.index >= 0 {
		r.finished = true
	}
}

func (r *collectedReasoning) appendDelta(
	output []adapteropenai.ResponsesOutputItem,
	base string,
	itemStatus adapteropenai.ResponsesOutputItemStatus,
	text string,
) []adapteropenai.ResponsesOutputItem {
	if text == "" {
		return output
	}

	startNew := r.index < 0 || r.finished
	if !startNew {
		output[r.index].Status = itemStatus
		output[r.index].Summary[0].Text += text

		return output
	}

	itemID := "rs_" + base
	if r.count > 0 {
		itemID += "_" + strconv.Itoa(r.count)
	}

	r.count++
	r.finished = false
	r.index = len(output)

	return append(
		output,
		adapteropenai.NewResponsesReasoningItem(
			itemID,
			itemStatus,
			[]adapteropenai.ResponsesSummaryPart{{Type: responsesPartSummaryText, Text: text}},
		),
	)
}

func (r *collectedReasoning) attachEncrypted(
	output []adapteropenai.ResponsesOutputItem,
	base string,
	itemStatus adapteropenai.ResponsesOutputItemStatus,
	encoded string,
) []adapteropenai.ResponsesOutputItem {
	if r.index >= 0 {
		output[r.index].EncryptedContent = encoded

		return output
	}

	itemID := "rs_" + base
	if r.count > 0 {
		itemID += "_" + strconv.Itoa(r.count)
	}

	r.count++
	r.index = len(output)
	r.finished = true
	item := adapteropenai.NewResponsesReasoningItem(
		itemID,
		itemStatus,
		[]adapteropenai.ResponsesSummaryPart{},
	)
	item.EncryptedContent = encoded

	return append(output, item)
}

func responsesOutputFromEvents(
	responseID string,
	events []adapterrender.Event,
	status adapteropenai.ResponsesStatus,
) []adapteropenai.ResponsesOutputItem {
	return responsesOutputFromEventsWithOptions(responseID, events, status, false)
}

func responsesOutputFromEventsWithOptions(
	responseID string,
	events []adapterrender.Event,
	status adapteropenai.ResponsesStatus,
	includeEncryptedReasoning bool,
) []adapteropenai.ResponsesOutputItem {
	output := make([]adapteropenai.ResponsesOutputItem, 0)
	base := responsesItemBase(responseID)
	itemStatus := responsesTerminalItemStatus(status)
	messageIndex := -1
	reasoning := collectedReasoning{index: -1, count: 0, finished: false}
	toolIndexes := make(map[int]int)
	webSearchIndexes := make(map[string]int)

	for _, event := range events {
		switch typed := event.(type) {
		case adapterrender.ReplayMetadata:
			output = applyCollectedReplayMetadata(
				output,
				&reasoning,
				base,
				itemStatus,
				typed,
				includeEncryptedReasoning,
			)
		case adapterrender.WebSearchCall:
			output = applyCollectedWebSearch(output, webSearchIndexes, base, itemStatus, typed)
		case adapterrender.Reference:
			appendCollectedReference(output, messageIndex, typed.Annotation)
		case adapterrender.TextDelta:
			if typed.Text != "" {
				reasoning.finish()
			}

			output, messageIndex = appendCollectedMessagePart(
				output,
				messageIndex,
				base,
				itemStatus,
				"output_text",
				typed.Text,
			)
		case adapterrender.RefusalDelta:
			if typed.Text != "" {
				reasoning.finish()
			}

			output, messageIndex = appendCollectedMessagePart(
				output,
				messageIndex,
				base,
				itemStatus,
				responsesPartRefusal,
				typed.Text,
			)
		case adapterrender.ReasoningDelta:
			output = reasoning.appendDelta(output, base, itemStatus, typed.Text)
		case adapterrender.ReasoningFinished:
			if reasoning.index >= 0 {
				output[reasoning.index].Status = adapteropenai.ResponsesOutputItemStatusCompleted
			}

			reasoning.finish()
		case adapterrender.ToolCallDelta:
			reasoning.finish()
			output = applyCollectedToolCalls(output, toolIndexes, base, itemStatus, typed.ToolCalls)
		}
	}

	return output
}

func applyCollectedReplayMetadata(
	output []adapteropenai.ResponsesOutputItem,
	reasoning *collectedReasoning,
	base string,
	itemStatus adapteropenai.ResponsesOutputItemStatus,
	meta adapterrender.ReplayMetadata,
	includeEncryptedReasoning bool,
) []adapteropenai.ResponsesOutputItem {
	if !includeEncryptedReasoning || meta.Part.Kind != adapterrender.SyntheticThoughtSignature {
		return output
	}

	encoded := adaptercontent.EncodeEncryptedReplay(meta.Part.Origin, meta.Part.Signature)
	if encoded == "" {
		return output
	}

	return reasoning.attachEncrypted(output, base, itemStatus, encoded)
}

func applyCollectedWebSearch(
	output []adapteropenai.ResponsesOutputItem,
	webSearchIndexes map[string]int,
	base string,
	itemStatus adapteropenai.ResponsesOutputItemStatus,
	event adapterrender.WebSearchCall,
) []adapteropenai.ResponsesOutputItem {
	itemID := event.ID
	if itemID == "" {
		itemID = "ws_" + base + "_" + strconv.Itoa(len(webSearchIndexes))
	}

	wsStatus := adapteropenai.ResponsesOutputItemStatus(event.Status)
	if wsStatus == "" {
		wsStatus = itemStatus
	}

	if idx, found := webSearchIndexes[itemID]; found {
		output[idx].Status = wsStatus
		if event.Query != "" {
			output[idx].Action = &adapteropenai.ResponsesWebSearchAction{
				Type:  "search",
				Query: event.Query,
			}
		}

		return output
	}

	webSearchIndexes[itemID] = len(output)

	return append(
		output,
		adapteropenai.NewResponsesWebSearchCallItem(itemID, wsStatus, event.Query),
	)
}

func appendCollectedReference(
	output []adapteropenai.ResponsesOutputItem,
	messageIndex int,
	annotation adapteropenai.ResponsesAnnotation,
) {
	if messageIndex < 0 {
		return
	}

	parts := output[messageIndex].Content
	if len(parts) == 0 {
		return
	}

	last := &parts[len(parts)-1]
	last.Annotations = append(last.Annotations, annotation)
}

func applyCollectedToolCalls(
	output []adapteropenai.ResponsesOutputItem,
	toolIndexes map[int]int,
	base string,
	itemStatus adapteropenai.ResponsesOutputItemStatus,
	toolCalls []adapteropenai.ToolCall,
) []adapteropenai.ResponsesOutputItem {
	for _, toolCall := range toolCalls {
		outputIndex, found := toolIndexes[toolCall.Index]
		if !found {
			outputIndex = len(output)
			toolIndexes[toolCall.Index] = outputIndex
			output = append(
				output,
				adapteropenai.NewResponsesFunctionCallItem(
					"fc_"+base+"_"+strconv.Itoa(toolCall.Index),
					adapteropenai.ResponsesCallID(base, toolCall),
					toolCall.Function.Name,
					toolCall.Function.Arguments,
					itemStatus,
				),
			)

			continue
		}

		item := &output[outputIndex]
		if toolCall.Function.Name != "" {
			item.Name = toolCall.Function.Name
		}

		item.Arguments += toolCall.Function.Arguments
	}

	return output
}

func appendCollectedMessagePart(
	output []adapteropenai.ResponsesOutputItem,
	messageIndex int,
	base string,
	status adapteropenai.ResponsesOutputItemStatus,
	kind string,
	text string,
) ([]adapteropenai.ResponsesOutputItem, int) {
	if text == "" {
		return output, messageIndex
	}

	if messageIndex < 0 {
		messageIndex = len(output)
		output = append(
			output,
			adapteropenai.NewResponsesMessageItem(
				"msg_"+base,
				status,
				[]adapteropenai.ResponsesContentPart{},
			),
		)
	}

	item := &output[messageIndex]
	contentCount := len(item.Content)
	if contentCount > 0 && item.Content[contentCount-1].Type == kind {
		if kind == responsesPartRefusal {
			item.Content[contentCount-1].Refusal += text
		} else {
			item.Content[contentCount-1].Text += text
		}

		return output, messageIndex
	}

	item.Content = append(item.Content, responsesContentPart(kind, text))

	return output, messageIndex
}
