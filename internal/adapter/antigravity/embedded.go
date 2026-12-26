package antigravity

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
)

// UnmarshalJSON decodes an Antigravity generation event.
//
// Code Assist can report an error after returning HTTP 200.
//
// Example:
//   - A status in an error envelope returns the same error as an HTTP failure.
func (chunk *streamChunk) UnmarshalJSON(data []byte) error {
	var wire struct {
		errorStatus

		TraceID  string `json:"traceId"`
		Response *struct {
			streamResponse

			Error *errorStatus `json:"error"`
		} `json:"response"`
		Error *errorStatus `json:"error"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		slog.Warn("adapter.antigravity.event_decode_failed", "err", err)

		return fmt.Errorf("decode Code Assist event: %w", err)
	}

	switch {
	case wire.Error != nil:
		return streamFailure(*wire.Error)
	case wire.Response != nil && wire.Response.Error != nil:
		return streamFailure(*wire.Response.Error)
	case wire.Response == nil && (wire.Code != 0 || wire.Status != ""):
		return streamFailure(wire.errorStatus)
	}

	chunk.TraceID = wire.TraceID
	if wire.Response != nil {
		chunk.Response = &wire.Response.streamResponse
	}

	return nil
}

func streamFailure(status errorStatus) error {
	const maxHTTPStatus = 600
	code := status.Code
	if code < http.StatusBadRequest || code >= maxHTTPStatus {
		code = http.StatusBadGateway
	}

	return classifyUpstreamError(code, status)
}
