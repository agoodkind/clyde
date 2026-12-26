package render

import "goodkind.io/clyde/internal/adapter/openai"

// EventReference identifies an attachment or a citation to output text.
const EventReference EventKind = "output_reference"

// Reference associates a source or a generated file with the current answer.
type Reference struct {
	Annotation openai.ResponsesAnnotation
}

func (Reference) isEvent()             {}
func (Reference) eventKind() EventKind { return EventReference }

// ChatAnnotations converts collected reference events to Chat annotations.
//
// Other events remain under the normal message collector.
//
// Results:
//   - annotations: sources and files in emission order.
func ChatAnnotations(events []Event) []openai.MessageAnnotation {
	var annotations []openai.MessageAnnotation

	for _, event := range events {
		if ref, ok := event.(Reference); ok {
			annotations = append(annotations, ref.Annotation.Chat())
		}
	}

	return annotations
}
