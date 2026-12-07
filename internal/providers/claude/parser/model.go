package parser

import (
	"bytes"
	"encoding/json"
	"io"
)

const (
	syntheticModel  = "<synthetic>"
	tailModelWindow = 64 * 1024
)

type modelLine struct {
	Type    EntryType       `json:"type"`
	Message json.RawMessage `json:"message"`
}

type modelMessage struct {
	Model string `json:"model"`
}

func assistantModel(entryType EntryType, rawMessage json.RawMessage) string {
	if entryType != EntryTypeAssistant || len(rawMessage) == 0 {
		return ""
	}

	var message modelMessage
	if err := json.Unmarshal(rawMessage, &message); err != nil {
		return ""
	}

	if message.Model == syntheticModel {
		return ""
	}

	return message.Model
}

func tailModel(reader io.ReaderAt, size int64) string {
	if size <= 0 {
		return ""
	}

	offset := max(size-tailModelWindow, 0)
	window := make([]byte, size-offset)
	readCount, err := reader.ReadAt(window, offset)
	if err != nil && err != io.EOF {
		return ""
	}

	lines := bytes.Split(window[:readCount], []byte("\n"))
	firstComplete := 0
	if offset > 0 {
		firstComplete = 1
	}

	for index := len(lines) - 1; index >= firstComplete; index-- {
		line := bytes.TrimSpace(lines[index])
		if len(line) == 0 {
			continue
		}

		var decoded modelLine
		if err := json.Unmarshal(line, &decoded); err != nil {
			continue
		}

		if model := assistantModel(decoded.Type, decoded.Message); model != "" {
			return model
		}
	}

	return ""
}
