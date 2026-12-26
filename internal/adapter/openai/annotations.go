package openai

// FilePath identifies the content that a generated attachment references.
type FilePath struct {
	FileID string `json:"file_id"`
}

// Chat translates an output annotation into the nested Chat wire format.
//
// Text offsets refer to characters in the assistant answer.
//
// Results:
//   - annotation: URL citation or downloadable file reference.
func (item ResponsesAnnotation) Chat() MessageAnnotation {
	var annotation MessageAnnotation
	annotation.Type = item.Type
	if item.FileID != "" {
		annotation.FilePath = &FilePath{FileID: item.FileID}
	} else {
		annotation.URLCitation = &URLCitation{
			URL:        item.URL,
			Title:      item.Title,
			StartIndex: item.StartIndex,
			EndIndex:   item.EndIndex,
		}
	}

	return annotation
}

// ResponsesAnnotationAdded identifies a new annotation in a streaming reply.
type ResponsesAnnotationAdded struct {
	Type            string              `json:"type"`
	ItemID          string              `json:"item_id"`
	OutputIndex     int                 `json:"output_index"`
	ContentIndex    int                 `json:"content_index"`
	AnnotationIndex int                 `json:"annotation_index"`
	Annotation      ResponsesAnnotation `json:"annotation"`
	SequenceNumber  int                 `json:"sequence_number"`
}

func (ResponsesAnnotationAdded) isResponsesStreamEvent() {}
