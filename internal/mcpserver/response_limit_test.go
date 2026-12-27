package mcpserver

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/v2/mcp"
)

func TestMCPStdoutWriterResponseLimit(t *testing.T) {
	const limit = 8 << 20
	const prefix = `{"jsonrpc":"2.0","id":"read","result":{"text":"`
	const suffix = `"}}` + "\n"
	const next = `{"jsonrpc":"2.0","id":2,"result":true}` + "\n"

	var output bytes.Buffer
	writer := newMCPStdoutWriter(&output)
	padding := limit - len(prefix) - len(suffix)
	atLimit := []byte(prefix + strings.Repeat("a", padding) + suffix)
	if _, err := writer.Write(atLimit); err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(output.Bytes(), atLimit) {
		t.Fatal("writer changed a response at the size limit")
	}

	output.Reset()

	// Replacing one byte with an escaped newline adds one byte on the wire.
	overLimit := []byte(prefix + strings.Repeat("a", padding-1) + `\n` + suffix)
	n, err := writer.Write(overLimit)
	if err != nil || n != len(overLimit) {
		t.Fatalf("oversized write consumed %d of %d bytes: %v", n, len(overLimit), err)
	}

	if _, err := writer.Write([]byte(next)); err != nil {
		t.Fatal(err)
	}

	line, err := output.ReadBytes('\n')
	if err != nil || len(line) > limit {
		t.Fatalf("invalid response line of %d bytes: %v", len(line), err)
	}

	var reply mcp.JSONRPCError
	if err := json.Unmarshal(line, &reply); err != nil {
		t.Fatal(err)
	}

	if reply.JSONRPC != "2.0" || reply.ID.Value() != "read" ||
		reply.Error.Code != mcp.INTERNAL_ERROR || !strings.Contains(reply.Error.Message, "8 MiB") {
		t.Fatal("writer did not return a size error for the original request")
	}

	if output.String() != next {
		t.Fatal("the next response did not survive the oversized write")
	}
}

func TestMCPStdoutWriterOversizedID(t *testing.T) {
	var output bytes.Buffer
	writer := newMCPStdoutWriter(&output)
	id := strings.Repeat("a", 8<<20)
	request := []byte(`{"jsonrpc":"2.0","id":"` + id + `","result":true}` + "\n")
	if _, err := writer.Write(request); err != nil {
		t.Fatal(err)
	}

	if output.Len() > 8<<20 {
		t.Fatal("the size error also exceeded the response limit")
	}

	var reply mcp.JSONRPCError
	if err := json.Unmarshal(output.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}

	if !reply.ID.IsNil() || !strings.Contains(reply.Error.Message, "shorter ID") {
		t.Fatal("expected a size error with a null ID")
	}
}
