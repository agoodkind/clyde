package clidriver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"goodkind.io/clyde/internal/adapter/clitransport"
)

const acpJSONRPCVersion = "2.0"

func (acpInitializeParams) RPCParams()      {}
func (acpSessionNewParams) RPCParams()      {}
func (acpSessionCloseParams) RPCParams()    {}
func (acpSetConfigOptionParams) RPCParams() {}
func (acpSessionPromptParams) RPCParams()   {}

// UpdateHandler receives streaming session/update notifications from agy acp.
type UpdateHandler func(update acpSessionUpdate)

// ACPClient speaks typed ACP JSON-RPC 2.0 over a stdio stream pair.
type ACPClient struct {
	*clitransport.RPCClient
}

// NewACPClient receives ACP notifications and permission requests over stdio.
//
// The reader starts before initialization and checks permission requests
// against the tools that Clyde exposes over MCP.
//
//   - A local shell request receives a rejection or cancellation.
//   - A bridged tool can receive permission for a single call.
func NewACPClient(stdin io.WriteCloser, stdout io.ReadCloser) *ACPClient {
	client := &ACPClient{RPCClient: nil}
	client.RPCClient = clitransport.NewRPCClient(
		stdin,
		stdout,
		acpJSONRPCVersion,
		acpMaxLineScannerBytes,
		client.receive,
		acpRoute,
	)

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
	params := acpSessionPromptParams{
		SessionID: sessionID,
		Prompt:    blocks,
	}

	var result acpSessionPromptResult
	consume := func(msg rpcEnvelope) error {
		var update acpSessionUpdateParams
		if err := json.Unmarshal(msg.Params, &update); err != nil {
			slog.WarnContext(ctx, "antigravity.acp.invalid_update", "err", err)

			return fmt.Errorf("decode agy session update: %w", err)
		}

		if onUpdate != nil {
			onUpdate(update.Update)
		}

		return nil
	}
	if err := c.CallWithUpdates(
		ctx,
		"session/prompt",
		params,
		&result,
		sessionID,
		consume,
	); err != nil {
		slog.WarnContext(ctx, "antigravity.acp.prompt_failed", "error_type", fmt.Sprintf("%T", err))

		return acpSessionPromptResult{}, fmt.Errorf("prompt agy session: %w", err)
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

func (c *ACPClient) call(
	ctx context.Context,
	method string,
	params clitransport.RPCParams,
	result clitransport.RPCResult,
) error {
	if err := c.CallTyped(ctx, method, params, result); err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.acp.call_failed",
			"method",
			method,
			"error_type",
			fmt.Sprintf("%T", err),
		)

		return fmt.Errorf("agy %s: %w", method, err)
	}

	return nil
}

func (c *ACPClient) cancelSession(ctx context.Context, sessionID string) {
	cancelParams := acpSessionCloseParams{SessionID: sessionID}
	params, err := clitransport.EncodeParams("session/cancel", cancelParams)
	if err != nil {
		slog.WarnContext(ctx, "antigravity.acp.cancel_encode_failed", "err", err)

		return
	}

	var notification rpcEnvelope
	notification.Method = "session/cancel"
	notification.Params = params
	if err := c.WriteEnvelope(ctx, notification); err != nil {
		slog.WarnContext(ctx, "antigravity.acp.cancel_failed", "err", err)
	}
}

func (c *ACPClient) receive(client *clitransport.RPCClient, msg rpcEnvelope) {
	if len(msg.ID) == 0 {
		return
	}

	ctx, cancel := clitransport.CleanupContext(context.Background())
	defer cancel()
	reply := permissionReply(msg)
	if err := client.WriteEnvelope(ctx, reply); err != nil {
		slog.Warn("antigravity.acp.permission_reply_failed", "err", err)
	}
}

func (*acpInitializeResult) RPCResult()    {}
func (*acpSessionNewResult) RPCResult()    {}
func (*acpSessionPromptResult) RPCResult() {}

func acpRoute(msg rpcEnvelope) string {
	if msg.Method != "session/update" || len(msg.ID) != 0 {
		return ""
	}

	var target acpSessionCloseParams
	if err := json.Unmarshal(msg.Params, &target); err != nil {
		slog.Warn("antigravity.acp.invalid_route", "err", err)

		return ""
	}

	return target.SessionID
}

func permissionReply(msg rpcEnvelope) rpcEnvelope {
	var reply rpcEnvelope
	reply.ID = msg.ID
	if msg.Method != "session/request_permission" {
		reply.Error = &clitransport.RPCError{
			Code:    -32601,
			Message: "method not supported: " + msg.Method,
		}

		return reply
	}

	var params acpPermissionRequestParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		reply.Error = &clitransport.RPCError{Code: -32602, Message: "invalid permission request"}

		return reply
	}

	decision := evaluatePermissionRequest(params)
	rawResult, err := json.Marshal(decision)
	if err != nil {
		reply.Error = &clitransport.RPCError{
			Code:    -32603,
			Message: "cannot encode permission response",
		}

		return reply
	}

	reply.Result = rawResult

	return reply
}

func (call acpPermissionToolCall) targetsBridge() bool {
	if call.ServerName != "" && call.ServerName != acpMCPServerName {
		return false
	}

	if call.Name == "call_mcp_tool" {
		route := call.RawInput
		if route == nil || route.ServerName != acpMCPServerName || route.ToolName == "" {
			return false
		}

		return call.Args == nil || *call.Args == *route
	}

	if call.Name != "" {
		return false
	}

	return call.ServerName == acpMCPServerName ||
		strings.HasPrefix(strings.TrimSpace(call.Title), acpMCPServerName+":")
}

func evaluatePermissionRequest(params acpPermissionRequestParams) acpPermissionResult {
	if params.ToolCall.targetsBridge() {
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
