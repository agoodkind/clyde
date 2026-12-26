package codex

import (
	"encoding/json"
	"testing"

	"goodkind.io/clyde/codexwire"
)

func TestPDFDocumentInput(t *testing.T) {
	req := ChatRequest{
		Model: "model",
		Messages: []ChatMessage{
			{
				Role: "user",
				Content: json.RawMessage(
					`[{"type":"file","file":{"filename":"invoice.pdf","file_data":"data:application/pdf;base64,JVBERi0xLjQ="}}]`,
				),
			},
		},
	}
	payload := BuildRequest(req, ResolvedAlias{Alias: "model"}, "")
	if len(payload.Input) != 1 || len(payload.Input[0].Content) != 1 {
		t.Fatalf("missing PDF: %+v", payload.Input)
	}

	part := payload.Input[0].Content[0]
	if part.Type != codexwire.ContentItemInputFile || part.Filename != "invoice.pdf" ||
		part.FileData != "data:application/pdf;base64,JVBERi0xLjQ=" {
		t.Fatalf("invalid document: %+v", part)
	}
}
