package adapter

import "goodkind.io/clyde/internal/adapter/openai"

const annotatedText = "output_text"

func (p *responsesStreamWriter) handleReference(annotation openai.ResponsesAnnotation) error {
	index := len(p.messageParts) - 1
	if index < 0 || p.messageParts[index].kind != annotatedText {
		return adapterErrUpstreamFailed("", "provider sent a reference without output text", nil)
	}

	state := &p.messageParts[index]
	event := openai.ResponsesAnnotationAdded{
		Type:            "response.output_text.annotation.added",
		ItemID:          p.messageItemID,
		OutputIndex:     p.messageOutputIndex,
		ContentIndex:    index,
		AnnotationIndex: len(state.annotations),
		Annotation:      annotation,
		SequenceNumber:  p.nextSeq(),
	}
	state.annotations = append(state.annotations, annotation)

	return p.marshalSend(event.Type, event)
}
