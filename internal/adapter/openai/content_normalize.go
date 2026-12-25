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
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL json.RawMessage `json:"image_url,omitempty"`
}

type openAIChatContentPart struct {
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

		return normalizeResponsesContentParts([]responsesInputContentPart{part})
	case '[':
		var parts []responsesInputContentPart
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return nil, fmt.Errorf("invalid input content: %w", err)
		}

		return normalizeResponsesContentParts(parts)
	default:
		return nil, errInvalidInputContentType
	}
}

func normalizeResponsesContentParts(parts []responsesInputContentPart) (json.RawMessage, error) {
	out := make([]openAIChatContentPart, 0, len(parts))
	for _, part := range parts {
		switch responsesInputPartType(part.Type) {
		case responsesInputPartText, responsesInputPartInputText, responsesInputPartOutputText:
			out = append(
				out,
				openAIChatContentPart{
					Type:     string(openAIChatContentPartText),
					Text:     part.Text,
					ImageURL: nil,
				},
			)
		case responsesInputPartImageURL, responsesInputPartInputImage:
			image, ok := normalizeResponsesInputImageURL(part.ImageURL)
			if !ok {
				continue
			}

			out = append(
				out,
				openAIChatContentPart{
					Type:     string(openAIChatContentPartImageURL),
					Text:     "",
					ImageURL: image,
				},
			)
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
