package anthropicbackend

import (
	"encoding/json"
	"testing"

	"goodkind.io/clyde/internal/adapter/openai"
)

func TestPDFDocumentInput(t *testing.T) {
	req := openai.ChatRequest{
		Model: "model",
		Messages: []openai.ChatMessage{
			{
				Role: "user",
				Content: json.RawMessage(
					`[{"type":"file","file":{"filename":"invoice.pdf","file_data":"data:application/pdf;base64,JVBERi0xLjQ="}}]`,
				),
			},
		},
	}
	payload, err := TranslateRequest(req, "", 64, "")
	if err != nil {
		t.Fatal(err)
	}

	if len(payload.Messages) != 1 || len(payload.Messages[0].Content) != 1 {
		t.Fatalf("missing PDF: %+v", payload.Messages)
	}

	part := anthContentBlockToWire(payload.Messages[0].Content[0])
	if part == nil || part.Type != "document" || part.Source == nil ||
		part.Source.Type != "base64" ||
		part.Source.MediaType != "application/pdf" ||
		part.Source.Data != "JVBERi0xLjQ=" {
		t.Fatalf("invalid document: %+v", part)
	}
}
