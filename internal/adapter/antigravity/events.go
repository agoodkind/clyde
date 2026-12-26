package antigravity

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
)

type eventField string

const (
	maxStreamEventBytes            = 8 << 20
	initialEventBytes              = 4 << 10
	fieldData           eventField = "data"
	fieldEvent          eventField = "event"
)

var errStreamEventTooLarge = errors.New("the Gemini stream event exceeds 8 MiB")

// scanStream serves both foreground generations and prompt cache pings.
func scanStream(
	ctx context.Context,
	body io.Reader,
	visit func(streamChunk) (bool, error),
) (bool, error) {
	scanner := bufio.NewScanner(body)
	scanner.Split(splitEventLine)
	scanner.Buffer(make([]byte, initialEventBytes), maxStreamEventBytes)

	var event streamEvent

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return false, geminiStreamError(ctx, "read", err)
		}

		line := scanner.Bytes()
		if len(line) != 0 {
			if err := event.add(line); err != nil {
				return false, err
			}

			// Code Assist can send consecutive JSON objects without a blank line.
			// Deliver each complete object before waiting for another read.
			if !event.terminal && !json.Valid(event.data) {
				continue
			}
		}

		if done, err := event.dispatch(ctx, visit); done || err != nil {
			return event.terminal, err
		}

		event = streamEvent{data: event.data[:0], raw: false, terminal: false}
	}

	if err := scanner.Err(); err != nil {
		return false, geminiStreamError(ctx, "scan", err)
	}

	if err := ctx.Err(); err != nil {
		return false, geminiStreamError(ctx, "read", err)
	}

	_, err := event.dispatch(ctx, visit)

	return event.terminal, err
}

// Event streams permit LF, CRLF, and CR. A read can end between CR and LF.
func splitEventLine(data []byte, atEOF bool) (int, []byte, error) {
	end := bytes.IndexAny(data, "\r\n")
	if end < 0 {
		if atEOF && len(data) > 0 {
			return len(data), data, nil
		}

		return 0, nil, nil
	}

	advance := end + 1
	if data[end] == '\r' {
		if advance == len(data) && !atEOF {
			return 0, nil, nil
		}

		if advance < len(data) && data[advance] == '\n' {
			advance++
		}
	}

	return advance, data[:end], nil
}

type streamEvent struct {
	data     []byte
	raw      bool
	terminal bool
}

func (event *streamEvent) add(line []byte) error {
	if len(event.data) == 0 && bytes.HasPrefix(bytes.TrimSpace(line), []byte("{")) {
		event.raw = true
	}

	if event.raw {
		return event.appendLine(line)
	}

	field, value, _ := bytes.Cut(line, []byte(":"))
	value = bytes.TrimPrefix(value, []byte(" "))

	switch eventField(field) {
	case fieldData:
		if bytes.Equal(bytes.TrimSpace(value), []byte("[DONE]")) {
			event.terminal = true

			return nil
		}

		return event.appendLine(value)
	case fieldEvent:
		event.terminal = string(value) == "done"
	}

	return nil
}

func (event *streamEvent) appendLine(line []byte) error {
	if len(event.data)+len(line)+1 > maxStreamEventBytes {
		return errStreamEventTooLarge
	}

	event.data = append(event.data, line...)
	event.data = append(event.data, '\n')

	return nil
}

func (event *streamEvent) dispatch(
	ctx context.Context,
	visit func(streamChunk) (bool, error),
) (bool, error) {
	// Some Code Assist streams omit blank lines between complete JSON objects.
	decoder := json.NewDecoder(bytes.NewReader(event.data))

	for {
		var chunk streamChunk

		err := decoder.Decode(&chunk)
		if errors.Is(err, io.EOF) {
			return event.terminal, nil
		}

		if err != nil {
			return false, geminiStreamError(ctx, "decode", err)
		}

		if chunk.Response == nil {
			return false, errMissingResponse
		}

		if done, visitErr := visit(chunk); done || visitErr != nil {
			return done, visitErr
		}
	}
}
