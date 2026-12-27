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
	"slices"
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
	bridgeCallsBufferSize   = 32
	maxMCPRequestBodyBytes  = 16 * 1024 * 1024
	bridgeCloseGrace        = 2 * time.Second
	bridgeReadHeaderTimeout = 10 * time.Second
	bridgeTokenBytes        = 32
	bridgeCallIDBytes       = 12
	bridgeComponent         = "adapter.clitransport.bridge"
	bridgeSessionKind       = "adapter.cli.mcp_bridge"
)

var errBridgePanic = errors.New("clitransport: tool bridge goroutine panic")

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

// ToolBridge reports caller-declared tools for one generation request.
type ToolBridge struct {
	calls       chan adapteropenai.ToolCall
	listener    net.Listener
	server      *http.Server
	token       string
	endpointURL string
	tools       []mcpToolDefinition
	registry    *livetrack.Registry[BridgeMeta]
	session     *livetrack.Session[BridgeMeta]
	log         *slog.Logger

	closeOnce sync.Once
}

// NewToolBridge starts a loopback HTTP MCP server advertising tools on [::1].
//
// The supervisor tracks the listener until request completion or shutdown.
//
// Results:
//   - bridge: running ToolBridge with EndpointURL and AuthToken ready.
//   - error: listener bind, token generation, or livetrack registration error.
func (s *Supervisor) NewToolBridge(
	ctx context.Context,
	tools []adapteropenai.Tool,
) (*ToolBridge, error) {
	log := s.log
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
	reg := s.bridges

	bridge := &ToolBridge{
		listener:    listener,
		server:      nil,
		token:       token,
		endpointURL: "http://" + listener.Addr().String() + mcpPath,
		tools:       defs,
		registry:    reg,
		session:     nil,
		log:         log,
		calls:       make(chan adapteropenai.ToolCall, bridgeCallsBufferSize),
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
			SkipIdleGrace: false,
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

// Calls reports tools that the client must run.
//
// The server waits for the request to end and never runs the tool locally.
//
//   - A read request includes the tool name, its arguments and a call ID.
func (b *ToolBridge) Calls() <-chan adapteropenai.ToolCall { return b.calls }

// Close stops the listener and interrupts all active tool requests.
//
// Results:
//   - error: listener shutdown error, if any.
func (b *ToolBridge) Close(reason string) error {
	if b == nil {
		return nil
	}

	var closeErr error
	b.closeOnce.Do(func() {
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

	var rpc RPCEnvelope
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
	rpc RPCEnvelope,
) {
	var params mcpCallToolParams
	if err := json.Unmarshal(rpc.Params, &params); err != nil || params.Name == "" {
		writeMCPError(writer, rpc.ID, -32602, "invalid tools/call parameters")

		return
	}

	if !slices.ContainsFunc(
		b.tools,
		func(tool mcpToolDefinition) bool {
			return tool.Name == params.Name
		},
	) {
		writeMCPError(writer, rpc.ID, -32602, "tool was not declared")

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

	call := adapteropenai.ToolCall{
		Index:    0,
		ID:       "call_" + callID,
		Type:     "function",
		Function: adapteropenai.ToolCallFunction{Name: params.Name, Arguments: string(args)},
	}

	// Wait for the driver to close the request. A reply here would let the
	// worker start another generation before the caller executes the tool.
	select {
	case b.calls <- call:
		<-request.Context().Done()
	case <-request.Context().Done():
	}
}

func writeMCPResult(writer http.ResponseWriter, rpcID json.RawMessage, payload mcpMarshaler) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		writeMCPError(writer, rpcID, -32603, "marshal MCP result failed")

		return
	}

	var reply RPCEnvelope
	reply.ID = rpcID
	reply.Result = encoded
	writeMCPReply(writer, reply)
}

func writeMCPReply(writer http.ResponseWriter, reply RPCEnvelope) {
	reply.JSONRPC = "2.0"
	raw, err := json.Marshal(reply)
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

func writeMCPError(writer http.ResponseWriter, rpcID json.RawMessage, code int, message string) {
	var reply RPCEnvelope
	reply.ID = rpcID
	reply.Error = &RPCError{Code: code, Message: message}
	writeMCPReply(writer, reply)
}

func randomHexToken(byteCount int) (string, error) {
	buf := make([]byte, byteCount)
	if _, err := rand.Read(buf); err != nil {
		slog.Warn("clitransport.bridge.random_bytes_failed", "err", err)

		return "", fmt.Errorf("read random bytes: %w", err)
	}

	return hex.EncodeToString(buf), nil
}
