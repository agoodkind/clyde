package mcpserver

// stdout serialization wrapper.
//
// The upstream mark3labs/mcp-go stdio transport runs handleNotifications on a
// dedicated goroutine and toolCallWorker on a worker pool. Both write
// JSON-RPC frames to the same [os.Stdout]. Some upstream paths
// (RequestSampling, ListRoots, RequestElicitation) write directly to the
// stdio writer without going through writeResponse, so they bypass the
// upstream writeMu. Two concurrent writes can interleave at the byte level,
// and the receiver sees torn JSON. Wrapping stdout in a writer that locks on
// every Write call serializes every byte regardless of the upstream code
// path.
//
// CLYDE-57: Tool-use concurrency API Error 400 on MCP notifications.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"

	"github.com/mark3labs/mcp-go/v2/mcp"
)

// Codex closes the MCP connection when a line exceeds 8 MiB. Count the
// complete encoded response, including the newline that mcp-go appends.
const maxStdoutFrameBytes = 8 << 20

var errOversizedRequest = errors.New("mcpserver: outgoing request or notification exceeds 8 MiB")

type frameHeader struct {
	// Preserve the JSON-RPC string or numeric ID without rounding large numbers.
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
}

// mcpStdoutWriter serializes writes to an underlying [io.Writer].
//
// Each Write call takes stdoutMu, writes the bytes once, and releases the
// lock. The mutex is never held across upstream tool work, network I/O, or
// context cancellation. Only the bytes hitting stdout are serialized.
type mcpStdoutWriter struct {
	stdoutMu sync.Mutex
	w        io.Writer
}

// newMCPStdoutWriter wraps w so concurrent Write calls do not interleave.
func newMCPStdoutWriter(w io.Writer) *mcpStdoutWriter {
	return &mcpStdoutWriter{
		stdoutMu: sync.Mutex{},
		w:        w,
	}
}

// Write serializes one complete JSON-RPC frame from mcp-go.
//
// A response above the size limit becomes a short error with the same ID.
// For example, a large reply to request 7 produces an error of this form:
//
//	{"jsonrpc":"2.0","id":7,"error":{"code":-32603,"message":"..."}}
func (m *mcpStdoutWriter) Write(frame []byte) (int, error) {
	if len(frame) <= maxStdoutFrameBytes {
		return m.writeFrame(frame)
	}

	slog.Warn(
		"mcp.stdio.frame_too_large",
		"concern",
		"mcp.server.requests",
		"component",
		"mcpserver",
		"bytes",
		len(frame),
		"max_bytes",
		maxStdoutFrameBytes,
	)

	reply, err := marshalOversizedResponseError(frame)
	if err != nil {
		return 0, err
	}

	if _, err := m.writeFrame(reply); err != nil {
		return 0, err
	}

	// The caller supplied the original frame and must not retry its tail.
	return len(frame), nil
}

func (m *mcpStdoutWriter) writeFrame(frame []byte) (int, error) {
	m.stdoutMu.Lock()
	defer m.stdoutMu.Unlock()
	written, err := m.w.Write(frame)
	if err == nil && written < len(frame) {
		err = io.ErrShortWrite
	}

	if err != nil {
		slog.Error("mcp.stdio.write_failed", "component", "mcpserver", "err", err)

		return written, fmt.Errorf("mcpserver: write stdout frame: %w", err)
	}

	return written, nil
}

func marshalOversizedResponseError(frame []byte) ([]byte, error) {
	var header frameHeader
	if err := json.Unmarshal(frame, &header); err != nil {
		slog.Warn("mcp.stdio.invalid_header", "component", "mcpserver", "err", err)

		return nil, fmt.Errorf("mcpserver: decode oversized frame header: %w", err)
	}

	if header.Method != "" {
		// A server request or notification cannot become a reply to a client request.
		return nil, errOversizedRequest
	}

	reply := mcp.NewJSONRPCError(
		mcp.NewRequestId(header.ID),
		mcp.INTERNAL_ERROR,
		"MCP response exceeds 8 MiB. Request fewer results or use clyde_export_transcript.",
		nil,
	)
	body, err := json.Marshal(reply)
	if err != nil {
		slog.Warn("mcp.stdio.encode_size_error_failed", "component", "mcpserver", "err", err)

		return nil, fmt.Errorf("mcpserver: encode response size error: %w", err)
	}

	if len(body) >= maxStdoutFrameBytes {
		reply.ID = mcp.NewRequestId(nil)
		reply.Error.Message = "MCP request ID exceeds the response size limit. Use a shorter ID."
		body, err = json.Marshal(reply)
		if err != nil {
			slog.Warn("mcp.stdio.encode_id_error_failed", "component", "mcpserver", "err", err)

			return nil, fmt.Errorf("mcpserver: encode request ID size error: %w", err)
		}
	}

	return append(body, '\n'), nil
}
