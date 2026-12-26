package openai_test

import (
	"encoding/json"
	"strings"
	"testing"

	"goodkind.io/clyde/internal/adapter/files"
	"goodkind.io/clyde/internal/adapter/openai"
)

func TestFileInputResolution(t *testing.T) {
	ctx := t.Context()
	store := files.Store{Dir: t.TempDir()}
	image, err := store.Save(
		ctx,
		files.Upload{Filename: "test.png", Purpose: "vision", MIMEType: "image/png"},
		strings.NewReader("img"),
	)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, raw, want string
		accepted        bool
	}{
		{
			"image",
			`{"type":"input_image","file_id":"` + image.ID + `"}`,
			"data:image/png;base64,aW1n",
			true,
		},
		{
			"image with a null URL",
			`{"type":"input_image","image_url":null,"file_id":"` + image.ID + `"}`,
			"data:image/png;base64,aW1n",
			true,
		},
		{"text", `{"type":"input_file","filename":"a.txt","file_data":"aGVsbG8="}`, "hello", true},
		{
			"input_audio",
			`{"type":"input_audio","input_audio":{"data":"YWJj","format":"mp3"}}`,
			"data:audio/mpeg;base64,YWJj",
			true,
		},
		{
			"audio",
			`{"type":"input_file","filename":"a.wav","file_data":"data:audio/wav;base64,YWJj"}`,
			"audio/wav",
			true,
		},
		{
			"video",
			`{"type":"input_file","filename":"a.mp4","file_data":"data:video/mp4;base64,YWJj"}`,
			"video/mp4",
			true,
		},
		{"missing", `{"type":"input_image","file_id":"file-clyde-missing"}`, "", false},
		{
			"conflict",
			`{"type":"input_file","file_data":"aGVsbG8=","file_id":"` + image.ID + `"}`,
			"",
			false,
		},
		{
			"unknown",
			`{"type":"input_file","file_data":"data:application/x-unknown;base64,aGVsbG8="}`,
			"",
			false,
		},
	} {
		t.Run(
			tc.name,
			func(t *testing.T) {
				raw, err := openai.NormalizeResponsesContent(json.RawMessage(tc.raw))
				if err != nil {
					t.Fatal(err)
				}

				messages := []openai.ChatMessage{{Role: "user", Content: raw}}
				changed, err := openai.ResolveAttachments(
					ctx,
					messages,
					openai.AttachmentOptions{Store: &store, AllowImages: true, AllowMedia: true},
				)
				if (err == nil) != tc.accepted || changed != tc.accepted ||
					!strings.Contains(string(messages[0].Content), tc.want) {
					t.Fatalf("unexpected attachment: %s, %v", messages[0].Content, err)
				}
			},
		)
	}
}

func TestChatAudioAttachment(t *testing.T) {
	content := `[{"type":"input_audio","input_audio":{"data":"YWJj","format":"wav"}}]`
	messages := []openai.ChatMessage{{Role: "user", Content: json.RawMessage(content)}}
	changed, err := openai.ResolveAttachments(
		t.Context(),
		messages,
		openai.AttachmentOptions{AllowMedia: true},
	)
	if err != nil || !changed ||
		!strings.Contains(string(messages[0].Content), "data:audio/wav;base64,YWJj") {
		t.Fatalf("unexpected audio: %s, %v", messages[0].Content, err)
	}
}
