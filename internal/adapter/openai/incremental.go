package openai

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
)

const (
	modelField = "model"
	inputField = "input"
)

var errResponsesObject = errors.New("expected a single Responses request object")

// LeadingModel reads a model only when it is the first request field.
//
// The caller keeps the prefix for the full parse.
//
// Results:
//   - model: the complete model name or an empty string for a late field.
func LeadingModel(prefix []byte) string {
	dec := jsontext.NewDecoder(bytes.NewReader(prefix))
	first, err := dec.ReadToken()
	if err != nil || first.Kind() != '{' {
		return ""
	}

	key, err := dec.ReadToken()
	if err != nil || key.String() != modelField {
		return ""
	}

	value, err := dec.ReadToken()
	if err != nil || value.Kind() != '"' {
		return ""
	}

	return value.String()
}

// ReadResponsesRequest decodes each input item separately.
//
// The callback receives the typed item and its original JSON. The decoder
// reuses the JSON buffer after the callback returns.
//
// Results:
//   - request: request metadata and field presence without the input array.
//   - error: invalid JSON or a consumer failure.
func ReadResponsesRequest(
	reader io.Reader,
	consume func(ResponsesInputMessage, json.RawMessage) error,
) (ResponsesRequest, error) {
	stream := responsesStream{
		decoder: jsontext.NewDecoder(reader),
		consume: consume,
		input:   ResponsesFieldAbsent,
		scalar:  nil,
	}
	var metadata bytes.Buffer
	if err := stream.readFields(jsontext.NewEncoder(&metadata)); err != nil {
		return ResponsesRequest{}, err
	}

	request, err := UnmarshalResponsesRequest(metadata.Bytes())
	request.Fields.streamedInput = stream.input
	request.Input = stream.scalar

	return request, err
}

type responsesStream struct {
	decoder *jsontext.Decoder
	consume func(ResponsesInputMessage, json.RawMessage) error
	input   ResponsesFieldPresence
	scalar  json.RawMessage
}

func (stream *responsesStream) readFields(encoder *jsontext.Encoder) error {
	decoder := stream.decoder
	first, err := decoder.ReadToken()
	if err != nil {
		return fmt.Errorf("read request object: %w", err)
	}

	if first.Kind() != '{' {
		return errResponsesObject
	}

	if err := encoder.WriteToken(jsontext.BeginObject); err != nil {
		return fmt.Errorf("start metadata: %w", err)
	}

	for decoder.PeekKind() == '"' {
		key, readErr := decoder.ReadToken()
		if readErr != nil {
			return fmt.Errorf("read request field: %w", readErr)
		}

		name := key.String()
		if strings.EqualFold(name, inputField) {
			if err := stream.readInput(); err != nil {
				return err
			}

			continue
		}

		if err := encoder.WriteToken(jsontext.String(name)); err != nil {
			return fmt.Errorf("write field name: %w", err)
		}

		value, readErr := decoder.ReadValue()
		if readErr != nil {
			slog.Warn("adapter.responses.field_read_failed", "offset", decoder.InputOffset())

			return fmt.Errorf("read field value: %w", readErr)
		}

		if err := encoder.WriteValue(value); err != nil {
			return fmt.Errorf("write field value: %w", err)
		}
	}

	if _, err := decoder.ReadToken(); err != nil {
		return fmt.Errorf("close request object: %w", err)
	}

	if _, err := decoder.ReadToken(); !errors.Is(err, io.EOF) {
		if err != nil {
			return fmt.Errorf("check trailing data: %w", err)
		}

		return errResponsesObject
	}

	if err := encoder.WriteToken(jsontext.EndObject); err != nil {
		return fmt.Errorf("close metadata: %w", err)
	}

	return nil
}

func (stream *responsesStream) readInput() error {
	if stream.input != ResponsesFieldAbsent {
		return errResponsesObject
	}

	decoder := stream.decoder
	if decoder.PeekKind() != '[' {
		raw, err := decoder.ReadValue()
		if err != nil {
			return fmt.Errorf("read scalar input: %w", err)
		}

		stream.input = responsesPresence(raw)
		if stream.input == ResponsesFieldNull {
			return nil
		}

		if raw.Kind() != '"' {
			return errResponsesObject
		}

		stream.scalar = bytes.Clone(raw)

		return nil
	}

	stream.input = ResponsesFieldEmpty
	if _, err := decoder.ReadToken(); err != nil {
		return fmt.Errorf("start input array: %w", err)
	}

	for decoder.PeekKind() != ']' {
		raw, err := decoder.ReadValue()
		if err != nil {
			return fmt.Errorf("read input item: %w", err)
		}

		stream.input = ResponsesFieldPresent
		var item ResponsesInputMessage
		if err := json.Unmarshal(raw, &item); err != nil {
			slog.Warn("adapter.responses.input_invalid", "offset", decoder.InputOffset())

			return fmt.Errorf("invalid input payload: %w", err)
		}

		if err := stream.consume(item, raw); err != nil {
			return err
		}
	}

	if _, err := decoder.ReadToken(); err != nil {
		return fmt.Errorf("close input array: %w", err)
	}

	return nil
}
