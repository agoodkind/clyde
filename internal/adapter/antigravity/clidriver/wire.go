// Package clidriver implements the Antigravity agy acp CLI driver behind
// internal/adapter/clitransport.
package clidriver

import (
	"encoding/json"
	"errors"
	"fmt"

	"goodkind.io/clyde/internal/adapter/clitransport"
)

const (
	acpProtocolVersion       = 1
	acpMCPServerName         = "clyde-tools"
	acpMCPServerTypeHTTP     = "http"
	acpUpdateAgentMessage    = "agent_message_chunk"
	acpUpdateAgentThought    = "agent_thought_chunk"
	acpUpdateUsage           = "usage_update"
	acpPermissionAllowOnce   = "allow_once"
	acpPermissionRejectOnce  = "reject_once"
	acpOutcomeSelected       = "selected"
	acpOutcomeCancelled      = "cancelled"
	acpContentTypeText       = "text"
	acpContentTypeImage      = "image"
	acpContentTypeAudio      = "audio"
	acpConfigOptionModel     = "model"
	acpConfigOptionEffort    = "thought_level"
	acpDefaultBinary         = "agy"
	acpDefaultSessionWorkDir = "/tmp"
	acpMaxLineScannerBytes   = 16 * 1024 * 1024
)

type rpcEnvelope = clitransport.RPCEnvelope

type acpInitializeParams struct {
	ProtocolVersion    int                   `json:"protocolVersion"`
	ClientCapabilities acpClientCapabilities `json:"clientCapabilities"`
}

type acpClientCapabilities struct {
	FS       acpFSCapabilities `json:"fs"`
	Terminal bool              `json:"terminal"`
}

type acpFSCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

type acpInitializeResult struct {
	ProtocolVersion int `json:"protocolVersion"`
}

type acpHTTPHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type acpMCPServer struct {
	Type    string          `json:"type"`
	Name    string          `json:"name"`
	URL     string          `json:"url"`
	Headers []acpHTTPHeader `json:"headers,omitempty"`
}

type acpSystemPromptMeta struct {
	Append string `json:"append,omitempty"`
}

type acpAntigravitySessionMeta struct {
	SystemPrompt *acpSystemPromptMeta `json:"systemPrompt,omitempty"`
}

type acpSessionMeta struct {
	Antigravity *acpAntigravitySessionMeta `json:"antigravity,omitempty"`
}

type acpSessionNewParams struct {
	CWD        string          `json:"cwd"`
	MCPServers []acpMCPServer  `json:"mcpServers"`
	Meta       *acpSessionMeta `json:"_meta,omitempty"`
}

type acpConfigOption struct {
	ID           string `json:"id"`
	CurrentValue string `json:"currentValue,omitempty"`
}

type acpSessionNewResult struct {
	SessionID     string            `json:"sessionId"`
	ConfigOptions []acpConfigOption `json:"configOptions,omitempty"`
}

type acpSessionCloseParams struct {
	SessionID string `json:"sessionId"`
}

type acpSetConfigOptionParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

type acpContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

type acpSessionPromptParams struct {
	SessionID string            `json:"sessionId"`
	Prompt    []acpContentBlock `json:"prompt"`
}

type acpTurnUsage struct {
	InputTokens        int `json:"inputTokens,omitempty"`
	OutputTokens       int `json:"outputTokens,omitempty"`
	TotalTokens        int `json:"totalTokens,omitempty"`
	CachedInputTokens  int `json:"cachedInputTokens,omitempty"`
	CachedReadTokens   int `json:"cachedReadTokens,omitempty"`
	CacheWriteTokens   int `json:"cacheWriteTokens,omitempty"`
	CachedWriteTokens  int `json:"cachedWriteTokens,omitempty"`
	ReasoningTokens    int `json:"reasoningTokens,omitempty"`
	ThoughtTokens      int `json:"thoughtTokens,omitempty"`
	ThoughtsTokenCount int `json:"thoughtsTokenCount,omitempty"`
}

type acpPromptResultAntigravityMeta struct {
	TurnUsage *acpTurnUsage `json:"turnUsage,omitempty"`
}

type acpPromptResultMeta struct {
	Antigravity *acpPromptResultAntigravityMeta `json:"antigravity,omitempty"`
}

type acpStopReason string

const (
	acpStopCancelled acpStopReason = "cancelled"
	acpStopMaxTokens acpStopReason = "max_tokens"
)

type acpSessionPromptResult struct {
	StopReason acpStopReason        `json:"stopReason,omitempty"`
	Usage      *acpTurnUsage        `json:"usage,omitempty"`
	Meta       *acpPromptResultMeta `json:"_meta,omitempty"`
}

type acpSessionUpdateParams struct {
	SessionID string           `json:"sessionId"`
	Update    acpSessionUpdate `json:"update"`
}

type acpSessionUpdate struct {
	SessionUpdate string           `json:"sessionUpdate"`
	Content       *acpContentBlock `json:"content,omitempty"`
	Usage         *acpTurnUsage    `json:"usage,omitempty"`
}

var errACPContent = errors.New(
	"agy agent chunk requires a content block with a type and valid text",
)

// UnmarshalJSON decodes agent content separately from tool metadata.
//
// ACP tool updates can include arrays. The MCP bridge reports tool calls,
// while session updates can report usage for any kind of event.
//
//   - A text chunk yields a single content block.
//   - A tool update with usage yields token counts without agent content.
func (u *acpSessionUpdate) UnmarshalJSON(data []byte) error {
	// ACP session/update selects the content shape by sessionUpdate.
	type fields acpSessionUpdate
	var frame struct {
		fields

		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(data, &frame); err != nil {
		return fmt.Errorf("decode ACP update: %w", err)
	}

	*u = acpSessionUpdate(frame.fields)
	if u.SessionUpdate != acpUpdateAgentMessage && u.SessionUpdate != acpUpdateAgentThought {
		return nil
	}

	var block struct {
		acpContentBlock

		Text *string `json:"text"`
	}
	if err := json.Unmarshal(frame.Content, &block); err != nil {
		return fmt.Errorf("decode ACP agent content: %w", err)
	}

	if block.Type == "" || (block.Type == acpContentTypeText && block.Text == nil) {
		return errACPContent
	}

	if block.Text != nil {
		block.acpContentBlock.Text = *block.Text
	}

	u.Content = &block.acpContentBlock

	return nil
}

type acpPermissionOption struct {
	OptionID string `json:"optionId"`
	Kind     string `json:"kind"`
	Name     string `json:"name,omitempty"`
}

// agy sends MCP routing fields in both rawInput and args for call_mcp_tool.
type acpMCPRoute struct {
	ServerName string `json:"ServerName"`
	ToolName   string `json:"ToolName"`
}

type acpPermissionToolCall struct {
	Name       string       `json:"name,omitempty"`
	RawInput   *acpMCPRoute `json:"rawInput,omitempty"`
	Args       *acpMCPRoute `json:"args,omitempty"`
	ToolCallID string       `json:"toolCallId,omitempty"`
	Title      string       `json:"title,omitempty"`
	Kind       string       `json:"kind,omitempty"`
	ServerName string       `json:"serverName,omitempty"`
}

type acpPermissionRequestParams struct {
	SessionID string                `json:"sessionId"`
	ToolCall  acpPermissionToolCall `json:"toolCall"`
	Options   []acpPermissionOption `json:"options"`
}

type acpPermissionOutcome struct {
	Outcome  string `json:"outcome"`
	OptionID string `json:"optionId,omitempty"`
}

type acpPermissionResult struct {
	Outcome acpPermissionOutcome `json:"outcome"`
}
