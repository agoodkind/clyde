package clitransport

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/livetrack"
)

const (
	mcpProtocolVersion      = "2024-11-05"
	mcpServerName           = "clyde-tool-bridge"
	mcpServerVersion        = "1.0.0"
	mcpPath                 = "/mcp"
	mcpContentTypeText      = "text"
	maxMCPRequestBodyBytes  = 16 * 1024 * 1024
	bridgeCloseGrace        = 2 * time.Second
	bridgeReadHeaderTimeout = 10 * time.Second
	bridgeTokenBytes        = 32
	bridgeCallIDBytes       = 12
	bridgeCallsBufferSize   = 32
	bridgeComponent         = "adapter.clitransport.bridge"
	bridgeSessionKind       = "adapter.cli.mcp_bridge"
	defaultBridgeWait       = 5 * time.Minute
)

var (
	errBridgeClosed      = errors.New("clitransport: tool bridge closed")
	errBridgeWaitTimeout = errors.New("clitransport: tool result wait timed out")
	errBridgePanic       = errors.New("clitransport: tool bridge goroutine panic")
)

// BridgeMeta records livetrack metadata for one loopback HTTP MCP server.
type BridgeMeta struct {
	Address   string
	ToolCount int
}

// IsLivetrackMeta satisfies the livetrack.Meta constraint.
//
// The marker method allows BridgeMeta to parameterize livetrack.Registry.
//
// Example metadata value:
//
//	BridgeMeta{Address: "[::1]:54321", ToolCount: 2}
//
// Results:
//   - none: compile-time interface marker with no runtime side effects.
func (BridgeMeta) IsLivetrackMeta() {}

type mcpMethod string

const (
	mcpMethodInitialize               mcpMethod = "initialize"
	mcpMethodNotificationsInitialized mcpMethod = "notifications/initialized"
	mcpMethodToolsList                mcpMethod = "tools/list"
	mcpMethodToolsCall                mcpMethod = "tools/call"
)

// BridgedToolCall describes one tool invocation received from a provider CLI.
type BridgedToolCall struct {
	ID        string
	Name      string
	Arguments json.RawMessage
}

type mcpRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpInitializeResult struct {
	ProtocolVersion string                `json:"protocolVersion"`
	Capabilities    mcpServerCapabilities `json:"capabilities"`
	ServerInfo      mcpImplementationInfo `json:"serverInfo"`
}

type mcpServerCapabilities struct {
	Tools mcpToolsCapability `json:"tools"`
}

type mcpToolsCapability struct {
	ListChanged bool `json:"listChanged"`
}

type mcpImplementationInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type mcpToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type mcpListToolsResult struct {
	Tools []mcpToolDefinition `json:"tools"`
}

type mcpCallToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type mcpTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpCallToolResult struct {
	Content []mcpTextContent `json:"content"`
	IsError bool             `json:"isError"`
}

type pendingToolCall struct {
	call     BridgedToolCall
	resultCh chan toolCallOutcome
}

type toolCallOutcome struct {
	output  string
	isError bool
}

// ToolBridge exposes caller-declared OpenAI tools over an ephemeral loopback
// HTTP MCP server on [::1]:0 and pauses each tool invocation until the caller
// returns its tool result on the next HTTP turn.
type ToolBridge struct {
	listener    net.Listener
	server      *http.Server
	token       string
	endpointURL string
	tools       []mcpToolDefinition
	waitTimeout time.Duration
	registry    *livetrack.Registry[BridgeMeta]
	session     *livetrack.Session[BridgeMeta]
	log         *slog.Logger

	mu        sync.Mutex
	closed    bool
	pending   map[string]*pendingToolCall
	callsCh   chan BridgedToolCall
	closeOnce sync.Once
}

// NewToolBridge starts a loopback HTTP MCP server advertising tools on [::1].
//
// The server registers with group so daemon reloads and shutdowns close it.
//
// Results:
//   - bridge: running ToolBridge with EndpointURL and AuthToken ready.
//   - error: listener bind, token generation, or livetrack registration error.
func NewToolBridge(
	ctx context.Context,
	group *livetrack.Group,
	tools []adapteropenai.Tool,
	waitTimeout time.Duration,
	log *slog.Logger,
) (*ToolBridge, error) {
	if waitTimeout <= 0 {
		waitTimeout = defaultBridgeWait
	}

	if log == nil {
		log = slog.Default()
	}

	if group == nil {
		group = livetrack.NewGroup(livetrack.GroupOptions{Log: log})
	}

	token, err := randomHexToken(bridgeTokenBytes)
	if err != nil {
		log.Warn("clitransport.bridge.token_failed", "err", err)

		return nil, fmt.Errorf("generate tool bridge token: %w", err)
	}

	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "[::1]:0")
	if err != nil {
		log.Warn("clitransport.bridge.listen_failed", "err", err)

		return nil, fmt.Errorf("listen loopback tool bridge: %w", err)
	}

	defs := buildMCPToolDefinitions(tools)
	reg := attachBridgeRegistry(group, log)

	bridge := &ToolBridge{
		listener:    listener,
		server:      nil,
		token:       token,
		endpointURL: "http://" + listener.Addr().String() + mcpPath,
		tools:       defs,
		waitTimeout: waitTimeout,
		registry:    reg,
		session:     nil,
		log:         log,
		mu:          sync.Mutex{},
		closed:      false,
		pending:     make(map[string]*pendingToolCall),
		callsCh:     make(chan BridgedToolCall, bridgeCallsBufferSize),
		closeOnce:   sync.Once{},
	}

	mux := http.NewServeMux()
	mux.HandleFunc(mcpPath, bridge.handleMCP)
	bridge.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: bridgeReadHeaderTimeout,
	}

	meta := BridgeMeta{
		Address:   listener.Addr().String(),
		ToolCount: len(defs),
	}
	sess, regErr := reg.Register(ctx, bridgeSessionKind, meta, bridge)
	if regErr != nil {
		_ = listener.Close()
		log.Warn("clitransport.bridge.register_failed", "address", meta.Address, "err", regErr)

		return nil, fmt.Errorf("register tool bridge in livetrack: %w", regErr)
	}

	bridge.session = sess

	serveCtx := context.WithoutCancel(ctx)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error(
					"clitransport.bridge.serve_panic",
					"err",
					fmt.Errorf("%w: %v", errBridgePanic, recovered),
				)
			}

			if bridge.registry != nil && bridge.session != nil {
				bridge.registry.Release(serveCtx, bridge.session, "clitransport.bridge.closed")
			}
		}()

		_ = bridge.server.Serve(listener)
	}()

	return bridge, nil
}

func buildMCPToolDefinitions(tools []adapteropenai.Tool) []mcpToolDefinition {
	defs := make([]mcpToolDefinition, 0, len(tools))
	for _, tool := range tools {
		schema := tool.Function.Parameters
		if len(strings.TrimSpace(string(schema))) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}

		defs = append(
			defs,
			mcpToolDefinition{
				Name:        tool.Function.Name,
				Description: tool.Function.Description,
				InputSchema: schema,
			},
		)
	}

	return defs
}

func attachBridgeRegistry(
	group *livetrack.Group,
	log *slog.Logger,
) *livetrack.Registry[BridgeMeta] {
	return livetrack.Attach(
		group,
		livetrack.MemberSpec{
			Phase:         livetrack.PhaseWorkers,
			QuietRelevant: false,
			CancelNoWait:  false,
		},
		livetrack.Options[BridgeMeta]{
			Component:     bridgeComponent,
			Concern:       supervisorConcern,
			Log:           log,
			PollEvery:     0,
			CloserGrace:   bridgeCloseGrace,
			ParallelClose: true,
			Now:           nil,
		},
	)
}

// EndpointURL returns the loopback HTTP URL for the MCP endpoint.
//
// Results:
//   - url: loopback URL formatted as http://[::1]:<port>/mcp.
func (b *ToolBridge) EndpointURL() string { return b.endpointURL }

// AuthToken returns the bearer token required on MCP requests.
//
// Results:
//   - token: random hex bearer token generated for this bridge instance.
func (b *ToolBridge) AuthToken() string { return b.token }

// Calls returns the channel that receives each incoming CLI tool invocation.
//
// Callers read from Calls while an ACP turn is active to emit OpenAI deltas.
//
// Results:
//   - calls: read-only channel of BridgedToolCall events.
func (b *ToolBridge) Calls() <-chan BridgedToolCall { return b.callsCh }

// PendingCount reports how many tool calls are currently parked waiting for
// caller results.
//
// Results:
//   - count: number of parked tool calls.
func (b *ToolBridge) PendingCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	return len(b.pending)
}

// DeliverToolResults unblocks every parked tool call present in results.
//
// Calls whose IDs are not present in results remain parked.
//
// Results:
//   - delivered: number of parked calls resolved from results.
//   - error: errBridgeClosed when the bridge is already closed.
func (b *ToolBridge) DeliverToolResults(results map[string]string) (int, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()

		return 0, errBridgeClosed
	}

	delivered := 0

	for callID, output := range results {
		entry, ok := b.pending[callID]
		if !ok {
			continue
		}

		delete(b.pending, callID)
		delivered++
		entry.resultCh <- toolCallOutcome{output: output, isError: false}
	}

	b.mu.Unlock()

	return delivered, nil
}

// CancelPending unblocks all parked tool calls with an error message.
//
// Callers invoke this when an HTTP turn is cancelled or the session resets.
//
// Results:
//   - none: resolves all parked handlers with isError=true.
func (b *ToolBridge) CancelPending(reason error) {
	message := "tool call cancelled"
	if reason != nil {
		message = reason.Error()
	}

	b.mu.Lock()
	pending := b.pending
	b.pending = make(map[string]*pendingToolCall)
	b.mu.Unlock()

	for _, entry := range pending {
		entry.resultCh <- toolCallOutcome{output: message, isError: true}
	}
}

// Close satisfies livetrack.Closer, cancels parked calls, and stops the HTTP
// listener.
//
// Results:
//   - error: listener shutdown error, if any.
func (b *ToolBridge) Close(reason string) error {
	if b == nil {
		return nil
	}

	var closeErr error
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		pending := b.pending
		b.pending = make(map[string]*pendingToolCall)
		b.mu.Unlock()

		for _, entry := range pending {
			entry.resultCh <- toolCallOutcome{output: errBridgeClosed.Error(), isError: true}
		}

		closeErr = b.server.Close()
		if errors.Is(closeErr, http.ErrServerClosed) {
			closeErr = nil
		}
	})

	return closeErr
}

func (b *ToolBridge) handleMCP(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)

		return
	}

	authHeader := strings.TrimSpace(request.Header.Get("Authorization"))
	expected := "Bearer " + b.token
	if subtle.ConstantTimeCompare([]byte(authHeader), []byte(expected)) != 1 {
		writer.WriteHeader(http.StatusUnauthorized)

		return
	}

	body, err := io.ReadAll(io.LimitReader(request.Body, maxMCPRequestBodyBytes))
	if err != nil {
		writeMCPError(writer, nil, -32700, "failed to read MCP request body")

		return
	}

	var rpc mcpRequest
	if err := json.Unmarshal(body, &rpc); err != nil {
		b.log.Warn("clitransport.bridge.invalid_json", "err", err)
		writeMCPError(writer, nil, -32700, "invalid JSON-RPC payload")

		return
	}

	b.log.Debug("clitransport.bridge.mcp_request", "method", rpc.Method)

	switch mcpMethod(rpc.Method) {
	case mcpMethodInitialize:
		result := mcpInitializeResult{
			ProtocolVersion: mcpProtocolVersion,
			Capabilities: mcpServerCapabilities{
				Tools: mcpToolsCapability{ListChanged: false},
			},
			ServerInfo: mcpImplementationInfo{
				Name:    mcpServerName,
				Version: mcpServerVersion,
			},
		}
		writeMCPResult(writer, rpc.ID, result)
	case mcpMethodNotificationsInitialized:
		writer.WriteHeader(http.StatusNoContent)
	case mcpMethodToolsList:
		writeMCPResult(writer, rpc.ID, mcpListToolsResult{Tools: b.tools})
	case mcpMethodToolsCall:
		b.handleToolsCall(writer, request, rpc)
	default:
		writeMCPError(writer, rpc.ID, -32601, "method not found: "+rpc.Method)
	}
}

func (b *ToolBridge) handleToolsCall(
	writer http.ResponseWriter,
	request *http.Request,
	rpc mcpRequest,
) {
	var params mcpCallToolParams
	if err := json.Unmarshal(rpc.Params, &params); err != nil || params.Name == "" {
		writeMCPError(writer, rpc.ID, -32602, "invalid tools/call parameters")

		return
	}

	args := params.Arguments
	if len(strings.TrimSpace(string(args))) == 0 {
		args = json.RawMessage(`{}`)
	}

	callID, err := randomHexToken(bridgeCallIDBytes)
	if err != nil {
		writeMCPError(writer, rpc.ID, -32603, "failed to allocate tool call id")

		return
	}

	call := BridgedToolCall{
		ID:        "call_" + callID,
		Name:      params.Name,
		Arguments: args,
	}
	entry := &pendingToolCall{
		call:     call,
		resultCh: make(chan toolCallOutcome, 1),
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		writeMCPToolTextResult(writer, rpc.ID, errBridgeClosed.Error(), true)

		return
	}

	b.pending[call.ID] = entry
	b.mu.Unlock()

	select {
	case b.callsCh <- call:
	case <-request.Context().Done():
		b.removePending(call.ID)
		writeMCPToolTextResult(writer, rpc.ID, request.Context().Err().Error(), true)

		return
	}

	b.waitForToolOutcome(writer, request, rpc.ID, call.ID, entry)
}

func (b *ToolBridge) waitForToolOutcome(
	writer http.ResponseWriter,
	request *http.Request,
	rpcID json.RawMessage,
	callID string,
	entry *pendingToolCall,
) {
	timer := time.NewTimer(b.waitTimeout)
	defer timer.Stop()

	select {
	case outcome := <-entry.resultCh:
		writeMCPToolTextResult(writer, rpcID, outcome.output, outcome.isError)
	case <-timer.C:
		b.removePending(callID)
		writeMCPToolTextResult(writer, rpcID, errBridgeWaitTimeout.Error(), true)
	case <-request.Context().Done():
		b.removePending(callID)
		writeMCPToolTextResult(writer, rpcID, request.Context().Err().Error(), true)
	}
}

func writeMCPToolTextResult(
	writer http.ResponseWriter,
	rpcID json.RawMessage,
	text string,
	isError bool,
) {
	writeMCPResult(
		writer,
		rpcID,
		mcpCallToolResult{
			Content: []mcpTextContent{{Type: mcpContentTypeText, Text: text}},
			IsError: isError,
		},
	)
}

func (b *ToolBridge) removePending(callID string) {
	b.mu.Lock()
	delete(b.pending, callID)
	b.mu.Unlock()
}

func writeMCPResult(writer http.ResponseWriter, rpcID json.RawMessage, payload mcpMarshaler) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		writeMCPError(writer, rpcID, -32603, "marshal MCP result failed")

		return
	}

	resp := mcpResponse{
		JSONRPC: "2.0",
		ID:      rpcID,
		Result:  encoded,
		Error:   nil,
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		writer.WriteHeader(http.StatusInternalServerError)

		return
	}

	writer.Header().Set("Content-Type", "application/json")
	_, _ = writer.Write(raw)
}

type mcpMarshaler interface {
	mcpResultMarker()
}

func (mcpInitializeResult) mcpResultMarker() {}
func (mcpListToolsResult) mcpResultMarker()  {}
func (mcpCallToolResult) mcpResultMarker()   {}

func writeMCPError(writer http.ResponseWriter, rpcID json.RawMessage, code int, message string) {
	resp := mcpResponse{
		JSONRPC: "2.0",
		ID:      rpcID,
		Result:  nil,
		Error:   &mcpRPCError{Code: code, Message: message},
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		writer.WriteHeader(http.StatusInternalServerError)

		return
	}

	writer.Header().Set("Content-Type", "application/json")
	_, _ = writer.Write(raw)
}

func randomHexToken(byteCount int) (string, error) {
	buf := make([]byte, byteCount)
	if _, err := rand.Read(buf); err != nil {
		slog.Warn("clitransport.bridge.random_bytes_failed", "err", err)

		return "", fmt.Errorf("read random bytes: %w", err)
	}

	return hex.EncodeToString(buf), nil
}
