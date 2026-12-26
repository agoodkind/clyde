package clidriver

import (
	"encoding/json"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/files"
	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/render"
)

func TestCLIStoresGeneratedMedia(t *testing.T) {
	store := files.Store{Dir: t.TempDir()}
	ctx := files.WithOutputStore(t.Context(), store)
	writer := &sliceEventWriter{}
	turn := activePromptTurn{writer: writer}
	frame := acpSessionUpdate{
		SessionUpdate: acpUpdateAgentMessage,
		Content: &acpContentBlock{
			Type:     "image",
			Data:     "AQID",
			MIMEType: "image/png",
		},
	}
	turn.handleUpdate(ctx, frame)
	if turn.writeErr != nil {
		t.Fatal(turn.writeErr)
	}

	refs := render.ChatAnnotations(writer.events)
	if len(refs) != 1 || refs[0].FilePath == nil {
		t.Fatalf("file references: %+v", refs)
	}

	content := `[{"type":"file","file":{"file_id":"` + refs[0].FilePath.FileID + `"}}]`
	messages := []openai.ChatMessage{{Role: "user", Content: json.RawMessage(content)}}
	changed, err := openai.ResolveAttachments(
		ctx,
		messages,
		openai.AttachmentOptions{Store: &store, AllowImages: true},
	)
	if err != nil || !changed ||
		!strings.Contains(string(messages[0].Content), "data:image/png;base64,AQID") {
		t.Fatalf("could not reuse generated media: %s, %v", messages[0].Content, err)
	}

	turn.handleUpdate(t.Context(), frame)
	if turn.writeErr == nil {
		t.Fatal("accepted media without authenticated storage")
	}
}
