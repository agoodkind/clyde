package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

type chatResponseFormatType string

var (
	errInvalidTextFormat     = errors.New("invalid text.format")
	errTextFormatSchema      = errors.New("text.format requires an object schema")
	errUnsupportedTextFormat = errors.New("unsupported text.format")
)

const (
	chatResponseFormatText       chatResponseFormatType = "text"
	chatResponseFormatJSONObject chatResponseFormatType = "json_object"
	chatResponseFormatJSONSchema chatResponseFormatType = "json_schema"
)

// ResponsesOutputSchema extracts the schema from the Responses text control.
//
// A provider that accepts a schema can use the object constraint for
// json_object. Text output does not require a schema.
//
// Example output for json_object
//
//	{"type":"object"}
func ResponsesOutputSchema(text json.RawMessage) (json.RawMessage, error) {
	if len(text) == 0 {
		return nil, nil
	}

	var control struct {
		Format struct {
			Type   chatResponseFormatType `json:"type"`
			Schema json.RawMessage        `json:"schema"`
		} `json:"format"`
	}
	if json.Unmarshal(text, &control) != nil {
		return nil, errInvalidTextFormat
	}

	if control.Format.Type == "" {
		return nil, nil
	}

	switch control.Format.Type {
	case chatResponseFormatText:
		return nil, nil
	case chatResponseFormatJSONSchema:
		schema := bytes.TrimSpace(control.Format.Schema)
		if len(schema) == 0 || schema[0] != '{' {
			return nil, errTextFormatSchema
		}

		return schema, nil
	case chatResponseFormatJSONObject:
		return json.RawMessage(`{"type":"object"}`), nil
	default:
		return nil, errUnsupportedTextFormat
	}
}

// MarshalResponsesTextForChatFormat converts a Chat output format.
//
// The Responses API reads structured output settings from text.format.
// A missing or plain text format does not require an override.
//
// Example output for a JSON object
//
//	{"format":{"type":"json_object"}}
func MarshalResponsesTextForChatFormat(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == string(responsesPresenceTokenNull) {
		return nil, nil
	}

	var request struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Name        string          `json:"name"`
			Description string          `json:"description,omitempty"`
			Schema      json.RawMessage `json:"schema"`
			Strict      *bool           `json:"strict,omitempty"`
		} `json:"json_schema"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, errors.New("invalid response_format")
	}

	var format json.RawMessage
	switch chatResponseFormatType(request.Type) {
	case chatResponseFormatText:
		return nil, nil
	case chatResponseFormatJSONObject:
		format = json.RawMessage(`{"type":"json_object"}`)
	case chatResponseFormatJSONSchema:
		if request.JSONSchema == nil || strings.TrimSpace(request.JSONSchema.Name) == "" {
			return nil, errors.New("response_format.json_schema requires a name and object schema")
		}

		schema := strings.TrimSpace(string(request.JSONSchema.Schema))
		if schema == "" || schema[0] != '{' {
			return nil, errors.New("response_format.json_schema requires a name and object schema")
		}

		encoded, err := json.Marshal(
			struct {
				Type        string          `json:"type"`
				Name        string          `json:"name"`
				Description string          `json:"description,omitempty"`
				Schema      json.RawMessage `json:"schema"`
				Strict      *bool           `json:"strict,omitempty"`
			}{
				Type:        "json_schema",
				Name:        request.JSONSchema.Name,
				Description: request.JSONSchema.Description,
				Schema:      request.JSONSchema.Schema,
				Strict:      request.JSONSchema.Strict,
			},
		)
		if err != nil {
			return nil, errors.New("marshal JSON schema format: " + err.Error())
		}

		format = encoded
	default:
		return nil, errors.New("unsupported response_format.type")
	}

	text, err := json.Marshal(
		struct {
			Format json.RawMessage `json:"format"`
		}{
			Format: format,
		},
	)
	if err != nil {
		return nil, errors.New("marshal Responses text format: " + err.Error())
	}

	return text, nil
}
