package clidriver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	acpJSONRPCVersion         = "2.0"
	acpInitialScannerBufBytes = 64 * 1024
)

var (
	errACPClosed      = errors.New("antigravity acp: client closed")
	errACPRemoteError = errors.New("antigravity acp: remote error")
	errACPPanic       = errors.New("antigravity acp: goroutine panic")
)

type acpPayload interface {
	acpPayloadMarker()
}

func (acpInitializeParams) acpPayloadMarker()      {}
func (acpAuthenticateParams) acpPayloadMarker()    {}
func (acpSessionNewParams) acpPayloadMarker()      {}
func (acpSessionCloseParams) acpPayloadMarker()    {}
func (acpSetConfigOptionParams) acpPayloadMarker() {}
func (acpSessionPromptParams) acpPayloadMarker()   {}
func (acpPermissionResult) acpPayloadMarker()      {}

type rpcReply struct {
	result json.RawMessage
	err    error
}

// UpdateHandler receives streaming session/update notifications from agy acp.
type UpdateHandler func(update acpSessionUpdate)

// ACPClient speaks typed ACP JSON-RPC 2.0 over a stdio stream pair.
type ACPClient struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser

	writeMu sync.Mutex
	nextID  atomic.Int64

	mu       sync.Mutex
	closed   bool
	pending  map[string]chan rpcReply
	handlers map[string]UpdateHandler

	done      chan struct{}
	closeOnce sync.Once
}

// NewACPClient wraps stdin and stdout pipes in a bidirectional ACP client.
//
// A background reader goroutine routes responses, streaming notifications,
// and permission requests until stdout reaches EOF or Close is called.
//
// Results:
//   - client: running ACPClient ready for Initialize and session methods.
func NewACPClient(stdin io.WriteCloser, stdout io.ReadCloser) *ACPClient {
	client := &ACPClient{
		stdin:     stdin,
		stdout:    stdout,
		writeMu:   sync.Mutex{},
		nextID:    atomic.Int64{},
		mu:        sync.Mutex{},
		closed:    false,
		pending:   make(map[string]chan rpcReply),
		handlers:  make(map[string]UpdateHandler),
		done:      make(chan struct{}),
		closeOnce: sync.Once{},
	}

	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error(
					"antigravity.acp.read_loop_panic",
					"err",
					fmt.Errorf("%w: %v", errACPPanic, recovered),
				)
			}
		}()

		client.readLoop()
	}()

	return client
}

// Initialize performs the ACP protocol handshake with host fs and terminal
// capabilities disabled so agy does not execute local host tools.
//
// Results:
//   - error: transport failure or remote JSON-RPC error.
func (c *ACPClient) Initialize(ctx context.Context) error {
	params := acpInitializeParams{
		ProtocolVersion: acpProtocolVersion,
		ClientCapabilities: acpClientCapabilities{
			FS:       acpFSCapabilities{ReadTextFile: false, WriteTextFile: false},
			Terminal: false,
		},
	}

	var result acpInitializeResult

	return c.call(ctx, "initialize", params, &result)
}

// Authenticate selects the OAuth authentication method on the ACP server.
//
// Results:
//   - error: transport failure or authentication error.
func (c *ACPClient) Authenticate(ctx context.Context) error {
	params := acpAuthenticateParams{MethodID: acpAuthMethodOAuth}

	return c.call(ctx, "authenticate", params, nil)
}

// NewSession opens a new ACP session with optional MCP servers and system
// prompt instructions.
//
// Results:
//   - result: session identifier and available configuration options.
//   - error: transport failure or remote JSON-RPC error.
func (c *ACPClient) NewSession(
	ctx context.Context,
	cwd string,
	servers []acpMCPServer,
	systemPrompt string,
) (acpSessionNewResult, error) {
	if cwd == "" {
		cwd = acpDefaultSessionWorkDir
	}

	if servers == nil {
		servers = []acpMCPServer{}
	}

	var meta *acpSessionMeta
	if trimmed := strings.TrimSpace(systemPrompt); trimmed != "" {
		meta = &acpSessionMeta{
			Antigravity: &acpAntigravitySessionMeta{
				SystemPrompt: &acpSystemPromptMeta{Append: trimmed},
			},
		}
	}

	params := acpSessionNewParams{
		CWD:        cwd,
		MCPServers: servers,
		Meta:       meta,
	}

	var result acpSessionNewResult
	if err := c.call(ctx, "session/new", params, &result); err != nil {
		return acpSessionNewResult{}, err
	}

	return result, nil
}

// SetConfigOption updates one named session option such as model or effort.
//
// Results:
//   - error: transport failure or remote JSON-RPC error.
func (c *ACPClient) SetConfigOption(
	ctx context.Context,
	sessionID string,
	configID string,
	value string,
) error {
	params := acpSetConfigOptionParams{
		SessionID: sessionID,
		ConfigID:  configID,
		Value:     value,
	}

	return c.call(ctx, "session/set_config_option", params, nil)
}

// Prompt sends one turn to sessionID and streams session/update notifications
// to onUpdate until the turn finishes.
//
// Results:
//   - result: terminal stopReason and turn usage metadata.
//   - error: transport failure, context cancellation, or remote error.
func (c *ACPClient) Prompt(
	ctx context.Context,
	sessionID string,
	blocks []acpContentBlock,
	onUpdate UpdateHandler,
) (acpSessionPromptResult, error) {
	if onUpdate != nil {
		c.setUpdateHandler(sessionID, onUpdate)
		defer c.clearUpdateHandler(sessionID)
	}

	params := acpSessionPromptParams{
		SessionID: sessionID,
		Prompt:    blocks,
	}

	var result acpSessionPromptResult
	if err := c.call(ctx, "session/prompt", params, &result); err != nil {
		return acpSessionPromptResult{}, err
	}

	return result, nil
}

// CloseSession closes an ACP session on the server.
//
// Results:
//   - error: transport failure or remote JSON-RPC error.
func (c *ACPClient) CloseSession(ctx context.Context, sessionID string) error {
	return c.call(ctx, "session/close", acpSessionCloseParams{SessionID: sessionID}, nil)
}

// Done closes when the background stdio read loop exits.
//
// Results:
//   - done: read-only channel closed after EOF or Close.
func (c *ACPClient) Done() <-chan struct{} { return c.done }

// Close closes the underlying pipes and fails all pending JSON-RPC calls.
//
// Results:
//   - error: nil after pipes are closed.
func (c *ACPClient) Close() error {
	c.closeOnce.Do(func() {
		c.failPending(errACPClosed)
		if c.stdin != nil {
			_ = c.stdin.Close()
		}

		if c.stdout != nil {
			_ = c.stdout.Close()
		}
	})

	return nil
}

func (c *ACPClient) call(
	ctx context.Context,
	method string,
	params acpPayload,
	out anyResult,
) error {
	rawParams, err := json.Marshal(params)
	if err != nil {
		slog.Warn("antigravity.acp.marshal_failed", "method", method, "err", err)

		return fmt.Errorf("marshal ACP %s params: %w", method, err)
	}

	idNum := c.nextID.Add(1)
	idKey := strconv.FormatInt(idNum, 10)
	replyCh := make(chan rpcReply, 1)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()

		return errACPClosed
	}

	c.pending[idKey] = replyCh
	c.mu.Unlock()

	envelope := rpcEnvelope{
		JSONRPC: acpJSONRPCVersion,
		ID:      json.RawMessage(idKey),
		Method:  method,
		Params:  rawParams,
		Result:  nil,
		Error:   nil,
	}
	if err := c.writeEnvelope(envelope); err != nil {
		c.removePending(idKey)
		slog.Warn("antigravity.acp.write_request_failed", "method", method, "err", err)

		return fmt.Errorf("write ACP %s request: %w", method, err)
	}

	select {
	case reply := <-replyCh:
		if reply.err != nil {
			return reply.err
		}

		if out != nil && len(reply.result) > 0 {
			if err := json.Unmarshal(reply.result, out); err != nil {
				slog.Warn("antigravity.acp.decode_failed", "method", method, "err", err)

				return fmt.Errorf("decode ACP %s result: %w", method, err)
			}
		}

		return nil
	case <-ctx.Done():
		c.removePending(idKey)
		slog.Warn("antigravity.acp.cancelled", "method", method, "err", ctx.Err())

		return fmt.Errorf("ACP %s cancelled: %w", method, ctx.Err())
	case <-c.done:
		c.removePending(idKey)

		return errACPClosed
	}
}

type anyResult interface {
	acpResultMarker()
}

func (*acpInitializeResult) acpResultMarker()    {}
func (*acpSessionNewResult) acpResultMarker()    {}
func (*acpSessionPromptResult) acpResultMarker() {}

func (c *ACPClient) writeEnvelope(envelope rpcEnvelope) error {
	raw, err := json.Marshal(envelope)
	if err != nil {
		slog.Warn("antigravity.acp.marshal_envelope_failed", "method", envelope.Method, "err", err)

		return fmt.Errorf("marshal ACP envelope: %w", err)
	}

	raw = append(raw, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	if _, err := c.stdin.Write(raw); err != nil {
		slog.Warn("antigravity.acp.write_line_failed", "method", envelope.Method, "err", err)

		return fmt.Errorf("write ACP line: %w", err)
	}

	return nil
}

func (c *ACPClient) readLoop() {
	defer func() {
		c.failPending(errACPClosed)
		close(c.done)
	}()

	scanner := bufio.NewScanner(c.stdout)
	scanner.Buffer(make([]byte, 0, acpInitialScannerBufBytes), acpMaxLineScannerBytes)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var msg rpcEnvelope
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}

		switch {
		case msg.Method != "" && len(msg.ID) > 0:
			c.handleServerRequest(msg)
		case msg.Method != "":
			c.handleNotification(msg)
		case len(msg.ID) > 0:
			c.handleResponse(msg)
		}
	}
}

func (c *ACPClient) handleResponse(msg rpcEnvelope) {
	idKey := strings.Trim(strings.TrimSpace(string(msg.ID)), `"`)
	c.mu.Lock()
	replyCh, hasPending := c.pending[idKey]
	if hasPending {
		delete(c.pending, idKey)
	}

	c.mu.Unlock()

	if !hasPending {
		return
	}

	if msg.Error != nil {
		replyCh <- rpcReply{
			result: nil,
			err:    fmt.Errorf("%w (%d): %s", errACPRemoteError, msg.Error.Code, msg.Error.Message),
		}

		return
	}

	replyCh <- rpcReply{result: msg.Result, err: nil}
}

func (c *ACPClient) handleNotification(msg rpcEnvelope) {
	if msg.Method != "session/update" {
		return
	}

	var params acpSessionUpdateParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		return
	}

	c.mu.Lock()
	handler := c.handlers[params.SessionID]
	c.mu.Unlock()

	if handler != nil {
		handler(params.Update)
	}
}

func (c *ACPClient) handleServerRequest(msg rpcEnvelope) {
	if msg.Method != "session/request_permission" {
		_ = c.writeEnvelope(rpcEnvelope{
			JSONRPC: acpJSONRPCVersion,
			ID:      msg.ID,
			Method:  "",
			Params:  nil,
			Result:  nil,
			Error:   &rpcError{Code: -32601, Message: "method not supported: " + msg.Method},
		})

		return
	}

	var params acpPermissionRequestParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		_ = c.writeEnvelope(rpcEnvelope{
			JSONRPC: acpJSONRPCVersion,
			ID:      msg.ID,
			Method:  "",
			Params:  nil,
			Result:  nil,
			Error:   &rpcError{Code: -32602, Message: "invalid permission request"},
		})

		return
	}

	decision := evaluatePermissionRequest(params)
	rawResult, err := json.Marshal(decision)
	if err != nil {
		return
	}

	_ = c.writeEnvelope(rpcEnvelope{
		JSONRPC: acpJSONRPCVersion,
		ID:      msg.ID,
		Method:  "",
		Params:  nil,
		Result:  rawResult,
		Error:   nil,
	})
}

func evaluatePermissionRequest(params acpPermissionRequestParams) acpPermissionResult {
	isBridgedMCP := strings.EqualFold(
		strings.TrimSpace(params.ToolCall.ServerName),
		acpMCPServerName,
	) ||
		strings.HasPrefix(
			strings.ToLower(strings.TrimSpace(params.ToolCall.Title)),
			acpMCPServerName+":",
		)

	if isBridgedMCP {
		for _, opt := range params.Options {
			if opt.Kind == acpPermissionAllowOnce {
				return acpPermissionResult{
					Outcome: acpPermissionOutcome{
						Outcome:  acpOutcomeSelected,
						OptionID: opt.OptionID,
					},
				}
			}
		}
	}

	for _, opt := range params.Options {
		if opt.Kind == acpPermissionRejectOnce {
			return acpPermissionResult{
				Outcome: acpPermissionOutcome{
					Outcome:  acpOutcomeSelected,
					OptionID: opt.OptionID,
				},
			}
		}
	}

	return acpPermissionResult{
		Outcome: acpPermissionOutcome{
			Outcome:  acpOutcomeCancelled,
			OptionID: "",
		},
	}
}

func (c *ACPClient) setUpdateHandler(sessionID string, handler UpdateHandler) {
	c.mu.Lock()
	c.handlers[sessionID] = handler
	c.mu.Unlock()
}

func (c *ACPClient) clearUpdateHandler(sessionID string) {
	c.mu.Lock()
	delete(c.handlers, sessionID)
	c.mu.Unlock()
}

func (c *ACPClient) removePending(idKey string) {
	c.mu.Lock()
	delete(c.pending, idKey)
	c.mu.Unlock()
}

func (c *ACPClient) failPending(err error) {
	c.mu.Lock()
	c.closed = true
	pending := c.pending
	c.pending = make(map[string]chan rpcReply)
	c.mu.Unlock()

	for _, ch := range pending {
		ch <- rpcReply{result: nil, err: err}
	}
}
