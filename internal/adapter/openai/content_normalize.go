package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

var errInvalidInputContentType = errors.New("invalid input content type")

type responsesInputContentPart struct {
	FileInput

	Refusal string `json:"refusal,omitempty"`

	Audio    *AudioInputRef  `json:"input_audio,omitempty"`
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL json.RawMessage `json:"image_url,omitempty"`
}

type openAIChatContentPart struct {
	File     *FileInput      `json:"file,omitempty"`
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL json.RawMessage `json:"image_url,omitempty"`
}

type imageURLObject struct {
	URL string `json:"url"`
}

// responsesInputPartType enumerates the OpenAI Responses-API input
// content-part type strings the adapter normalizes into the OpenAI
// chat-completion content-part shape.
type responsesInputPartType string

const (
	responsesInputPartText       responsesInputPartType = "text"
	responsesInputPartInputText  responsesInputPartType = "input_text"
	responsesInputPartOutputText responsesInputPartType = "output_text"
	responsesInputPartImageURL   responsesInputPartType = "image_url"
	responsesInputPartInputImage responsesInputPartType = "input_image"
	responsesInputPartFile       responsesInputPartType = "input_file"
)

// NormalizeResponsesContent converts Responses content into Chat content JSON.
//
// Plain strings remain unchanged while part objects and arrays rewrite
// input_text and output_text parts to text and normalize string input_image
// URLs into image_url objects.
//
// Example:
//
//	[{"type":"input_image","image_url":"data:image/png;base64,AQ=="}]
//	-> [{"type":"image_url","image_url":{"url":"data:image/png;base64,AQ=="}}]
func NormalizeResponsesContent(raw json.RawMessage) (json.RawMessage, error) {
	return (*InputProjection)(nil).normalizeContent(raw, "content")
}

func (p *InputProjection) normalizeContent(
	raw json.RawMessage,
	field string,
) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == string(responsesPresenceTokenNull) {
		return json.RawMessage(`""`), nil
	}

	switch trimmed[0] {
	case '"':
		return trimmed, nil
	case '{':
		var part responsesInputContentPart
		if err := json.Unmarshal(trimmed, &part); err != nil {
			slog.Warn(
				"adapter.openai.input_content_invalid",
				"concern",
				"adapter.chat.dispatch",
				"shape",
				"object",
				"err",
				err,
			)

			return nil, fmt.Errorf("invalid input content: %w", err)
		}

		return p.normalizeResponsesContentParts(field, []responsesInputContentPart{part})
	case '[':
		var parts []responsesInputContentPart
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return nil, fmt.Errorf("invalid input content: %w", err)
		}

		return p.normalizeResponsesContentParts(field, parts)
	default:
		return nil, errInvalidInputContentType
	}
}

func (p *InputProjection) normalizeResponsesContentParts(
	field string,
	parts []responsesInputContentPart,
) (json.RawMessage, error) {
	out := make([]openAIChatContentPart, 0, len(parts))
	for index, part := range parts {
		switch responsesInputPartType(part.Type) {
		case responsesInputPartFile, responsesInputPartType(openAIChatContentPartInputAudio):
			file := &part.FileInput
			if part.Type == string(openAIChatContentPartInputAudio) {
				var err error
				file, err = audioFile(part.Audio)
				if err != nil {
					return nil, err
				}
			}

			out = append(
				out,
				openAIChatContentPart{
					Type:     chatFilePart,
					Text:     "",
					ImageURL: nil,
					File:     file,
				},
			)
		case responsesInputPartText,
			responsesInputPartInputText,
			responsesInputPartOutputText,
			responsesInputPartType(responsesContentPartRefusal):
			out = append(out, part.chatText())
		case responsesInputPartImageURL, responsesInputPartInputImage:
			if part.FileID != "" {
				imageURL := bytes.TrimSpace(part.ImageURL)
				if len(imageURL) != 0 && !bytes.Equal(imageURL, jsonNull) {
					return nil, errAttachment
				}

				out = append(
					out,
					openAIChatContentPart{
						Type:     "input_image",
						Text:     "",
						ImageURL: nil,
						File:     &part.FileInput,
					},
				)

				continue
			}

			image, ok := normalizeResponsesInputImageURL(part.ImageURL)
			if !ok {
				return nil, errAttachment
			}

			out = append(
				out,
				openAIChatContentPart{
					Type:     string(openAIChatContentPartImageURL),
					Text:     "",
					ImageURL: image,
					File:     nil,
				},
			)
		default:
			if p == nil {
				return nil, fmt.Errorf("%w at %s[%d]", errInvalidInputContentType, field, index)
			}

			p.unsupported(fmt.Sprintf(".%s[%d]", field, index), part.Type)
		}
	}

	if len(out) == 0 {
		return json.RawMessage(`""`), nil
	}

	buf, err := json.Marshal(out)
	if err != nil {
		slog.Warn(
			"adapter.openai.input_content_marshal_failed",
			"concern",
			"adapter.chat.dispatch",
			"err",
			err,
		)

		return nil, fmt.Errorf("failed to normalize input content: %w", err)
	}

	return buf, nil
}

func (part responsesInputContentPart) chatText() openAIChatContentPart {
	var text openAIChatContentPart
	text.Type = string(openAIChatContentPartText)
	text.Text = part.Text
	if part.Type == string(responsesContentPartRefusal) {
		text.Text = part.Refusal
	}

	return text
}

func normalizeResponsesInputImageURL(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == string(responsesPresenceTokenNull) {
		return nil, false
	}

	if trimmed[0] == '{' {
		return json.RawMessage(trimmed), true
	}

	if trimmed[0] != '"' {
		return nil, false
	}

	var imageURL string
	if err := json.Unmarshal(raw, &imageURL); err != nil {
		return nil, false
	}

	encoded, err := json.Marshal(imageURLObject{URL: imageURL})
	if err != nil {
		return nil, false
	}

	return encoded, true
}
