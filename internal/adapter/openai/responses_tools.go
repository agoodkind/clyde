package openai

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	adaptercontent "goodkind.io/clyde/internal/adapter/content"
)

// responsesToolLabelUnnamed labels a dropped entry that carries no usable
// type discriminator and no function shape.
const responsesToolLabelUnnamed = "unnamed"

// responsesToolLabelMalformed labels a dropped entry whose JSON could not
// be decoded as a tool object.
const responsesToolLabelMalformed = "malformed"

// responsesToolLabelUnsupported labels a dropped entry whose type is not a
// recognized OpenAI built-in or custom tool kind. Clamping unrecognized
// types to this fixed label keeps an arbitrary client-supplied type string
// out of the compatibility warning, because warnings must not carry request
// values.
const responsesToolLabelUnsupported = "unsupported"

const (
	// ResponsesInputTypeToolSearchCall is the Responses input item type for a
	// client-executed tool discovery invocation.
	ResponsesInputTypeToolSearchCall = "tool_search_call"
	// ResponsesInputTypeToolSearchOutput is the Responses input item type for
	// client-executed tool discovery results.
	ResponsesInputTypeToolSearchOutput = "tool_search_output"
	// ResponsesInputTypeCustomToolCall is the Responses input item type for a
	// freeform custom tool invocation.
	ResponsesInputTypeCustomToolCall = "custom_tool_call"
	// ResponsesInputTypeCustomToolCallOutput is the Responses input item type
	// for a freeform custom tool result.
	ResponsesInputTypeCustomToolCallOutput = "custom_tool_call_output"
	// ResponsesInputTypeReasoning is the Responses input item type for a prior
	// model reasoning summary or plain-text reasoning block.
	ResponsesInputTypeReasoning = "reasoning"
	// ResponsesInputTypeCompaction identifies a provider's context checkpoint.
	ResponsesInputTypeCompaction = "compaction"
	// ResponsesInputTypeAdditionalTools is the Responses input item type for
	// dynamically injected tool definitions.
	ResponsesInputTypeAdditionalTools = "additional_tools"

	responsesToolTypeToolSearch  = "tool_search"
	responsesToolExecutionClient = "client"
	responsesToolSearchName      = "tool_search"
)

// ProjectedToolKind identifies which Responses wire item shape a projected
// provider function tool must restore to when the model invokes it.
type ProjectedToolKind int

const (
	// ProjectedToolKindFunction restores to a Responses function_call item.
	ProjectedToolKindFunction ProjectedToolKind = iota
	// ProjectedToolKindCustom restores to a Responses custom_tool_call item.
	ProjectedToolKindCustom
	// ProjectedToolKindToolSearch restores to a Responses tool_search_call item.
	ProjectedToolKindToolSearch
)

// CustomToolInputSchema defines the arguments for a freeform tool.
//
// Providers that require function tools accept the raw payload as a
// single string. The caller supplies the text in the input field.
//
// Example arguments
//
//	{"input":"replace line 2"}
func CustomToolInputSchema() json.RawMessage {
	return json.RawMessage(
		`{"type":"object","properties":{"input":{"type":"string",` +
			`"description":"Raw tool input payload."}},` +
			`"required":["input"],"additionalProperties":false}`,
	)
}

// defaultToolSearchSchema is the fallback JSON Schema used when a client
// `type: "tool_search"` tool omits an explicit parameters schema.
var defaultToolSearchSchema = json.RawMessage(
	`{"type":"object","properties":{"query":{"type":"string",` +
		`"description":"Search query for deferred tools."},` +
		`"limit":{"type":"number","description":"Maximum number of tools to return."}},` +
		`"required":["query"],"additionalProperties":false}`,
)

// knownDroppableToolTypes is the set of recognized OpenAI Responses built-in
// tool kinds Clyde drops when projecting to a chat-completions provider. Only
// these stable discriminators are safe to report verbatim in a dropped-tool
// warning label; any other type clamps to "unsupported".
var knownDroppableToolTypes = map[string]bool{
	"web_search":           true,
	"web_search_preview":   true,
	"file_search":          true,
	"computer_use":         true,
	"computer_use_preview": true,
	"code_interpreter":     true,
	"image_generation":     true,
	"local_shell":          true,
	"mcp":                  true,
	"tool_search":          true,
}

type responsesWebSearchFilters struct {
	AllowedDomains []string `json:"allowed_domains"`
}

// responsesToolEnvelope is the lenient view of one Responses `tools`
// entry. It mirrors the fields Tool.UnmarshalJSON reads, but it is decoded
// per element without the strict type rejection so built-in and custom
// tools decode into fields the classifier can inspect instead of failing
// the whole request. The Responses tools array is an external contract
// that mixes client function tools with OpenAI built-ins, so it stays raw
// until this classifier splits it.
type responsesToolEnvelope struct {
	Tools             []json.RawMessage          `json:"tools"`
	Type              string                     `json:"type"`
	Execution         string                     `json:"execution"`
	Function          *ToolFunctionSchema        `json:"function"`
	Name              string                     `json:"name"`
	Description       string                     `json:"description"`
	Parameters        json.RawMessage            `json:"parameters"`
	InputSchema       json.RawMessage            `json:"input_schema"`
	Format            json.RawMessage            `json:"format"`
	Strict            *bool                      `json:"strict"`
	ExternalWebAccess *bool                      `json:"external_web_access"`
	Filters           *responsesWebSearchFilters `json:"filters"`
}

// ExtractResponsesWebSearchTool scans a raw Responses `tools` array and
// returns the first built-in web_search or web_search_preview configuration.
func ExtractResponsesWebSearchTool(raw json.RawMessage) *WebSearchTool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == string(responsesPresenceTokenNull) {
		return nil
	}

	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil
	}

	for _, entry := range entries {
		var env responsesToolEnvelope
		if err := json.Unmarshal(entry, &env); err != nil {
			continue
		}

		if env.Type != "web_search" && env.Type != "web_search_preview" {
			continue
		}

		var allowedDomains []string
		if env.Filters != nil && len(env.Filters.AllowedDomains) > 0 {
			allowedDomains = append([]string(nil), env.Filters.AllowedDomains...)
		}

		return &WebSearchTool{
			ExternalWebAccess: env.ExternalWebAccess,
			AllowedDomains:    allowedDomains,
		}
	}

	return nil
}

// SplitResponsesTools leniently parses a Responses `tools` array. It keeps
// function, custom, namespace, and client tool_search tools as typed Tool
// values and reports the tool `type` label of every entry it drops (server
// built-ins Clyde cannot project to a chat-completions provider), so the
// caller can forward the projected tools and warn about the dropped ones.
// A nil or empty raw yields (nil, nil). Malformed entries are dropped and
// reported with the label "malformed".
func SplitResponsesTools(raw json.RawMessage) (functionTools []Tool, droppedTypes []string) {
	return splitTools(raw, nil)
}

// SplitResponsesToolsWithDiscovered parses top-level Responses `tools` and
// merges any tools returned by earlier client `tool_search_output` items,
// deduplicating by projected function name while preserving declaration order.
func SplitResponsesToolsWithDiscovered(
	raw json.RawMessage,
	discovered []json.RawMessage,
) ([]Tool, []string) {
	return splitToolsWithDiscovered(raw, discovered, nil)
}

// ExtractDiscoveredToolsFromInput scans a raw Responses `input` JSON array
// and returns the raw `tools` arrays from every `tool_search_output` and
// `additional_tools` item.
func ExtractDiscoveredToolsFromInput(inputRaw json.RawMessage) []json.RawMessage {
	trimmed := bytes.TrimSpace(inputRaw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil
	}

	var items []ResponsesInputMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil
	}

	var discovered []json.RawMessage

	for _, item := range items {
		if item.HasDiscoveredTools() {
			discovered = append(discovered, item.Tools)
		}
	}

	return discovered
}

type qualifiedFunction struct {
	kind      ProjectedToolKind
	namespace string
	name      string
}

// ProjectFunctionName combines a namespace and function into a stable ID.
func ProjectFunctionName(namespace, name string) string {
	if namespace == "" {
		return name
	}

	digest := sha256.Sum256([]byte(namespace + "\x00" + name))

	return fmt.Sprintf("ns_%x_%.40s", digest[:10], name)
}

func splitToolsWithDiscovered(
	raw json.RawMessage,
	discovered []json.RawMessage,
	names map[string]qualifiedFunction,
) ([]Tool, []string) {
	tools, dropped := splitTools(raw, names)
	if len(discovered) == 0 {
		return tools, dropped
	}

	seen := make(map[string]bool, len(tools))
	for _, tool := range tools {
		seen[tool.Function.Name] = true
	}

	for _, batch := range discovered {
		extra, _ := splitTools(batch, names)
		for _, tool := range extra {
			if seen[tool.Function.Name] {
				continue
			}

			seen[tool.Function.Name] = true
			tools = append(tools, tool)
		}
	}

	return tools, dropped
}

func splitTools(
	raw json.RawMessage,
	names map[string]qualifiedFunction,
) ([]Tool, []string) {
	var functionTools []Tool
	var droppedTypes []string

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == string(responsesPresenceTokenNull) {
		return nil, nil
	}

	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, nil
	}

	for _, entry := range entries {
		var env responsesToolEnvelope
		if err := json.Unmarshal(entry, &env); err != nil {
			droppedTypes = append(droppedTypes, responsesToolLabelMalformed)
			continue
		}

		if env.Type == "namespace" {
			nested, dropped := namespaceTools(env, names)
			functionTools = append(functionTools, nested...)
			droppedTypes = append(droppedTypes, dropped...)

			continue
		}

		if env.Type == responsesToolTypeToolSearch {
			if env.Execution != "" && env.Execution != responsesToolExecutionClient {
				droppedTypes = append(droppedTypes, droppedToolLabel(env))
				continue
			}

			functionTools = append(functionTools, toolSearchFromEnvelope(env, names))
			continue
		}

		if env.Type == string(openAIToolWireTypeCustom) {
			tool, ok := customToolFromEnvelope(env, "", "", names)
			if !ok {
				droppedTypes = append(droppedTypes, responsesToolLabelMalformed)
				continue
			}

			functionTools = append(functionTools, tool)
			continue
		}

		if envelopeIsFunctionTool(env) {
			functionTools = append(functionTools, toolFromEnvelope(env))
			continue
		}

		droppedTypes = append(droppedTypes, droppedToolLabel(env))
	}

	return functionTools, droppedTypes
}

// envelopeIsFunctionTool reports whether a decoded entry is a client
// function tool. An entry qualifies when its type is "function", when it
// carries a nested function object, or when it carries a top-level name
// plus a parameters or input_schema schema and no non-function type. Any
// other entry (web_search, file_search, computer_use, mcp) is a server
// built-in tool the chat-completions projection drops.
func envelopeIsFunctionTool(env responsesToolEnvelope) bool {
	if env.Type == string(openAIToolWireTypeFunction) {
		return true
	}

	if env.Function != nil {
		return true
	}

	if env.Type != string(openAIToolWireTypeEmpty) {
		return false
	}

	if env.Name == "" {
		return false
	}

	return len(env.Parameters) > 0 || len(env.InputSchema) > 0
}

// toolFromEnvelope builds a typed function Tool from a decoded entry. It
// reuses the same nested-vs-flattened field mapping Tool.UnmarshalJSON
// applies, without calling the strict unmarshal that rejects built-ins.
func toolFromEnvelope(env responsesToolEnvelope) Tool {
	if env.Function != nil {
		return Tool{Type: string(openAIToolWireTypeFunction), Function: *env.Function, Format: nil}
	}

	parameters := env.Parameters
	if len(parameters) == 0 {
		parameters = env.InputSchema
	}

	return Tool{
		Type: string(openAIToolWireTypeFunction),
		Function: ToolFunctionSchema{
			Name:        env.Name,
			Description: env.Description,
			Parameters:  parameters,
			Strict:      env.Strict,
		},
		Format: nil,
	}
}

func toolSearchFromEnvelope(
	env responsesToolEnvelope,
	names map[string]qualifiedFunction,
) Tool {
	parameters := env.Parameters
	if len(bytes.TrimSpace(parameters)) == 0 {
		parameters = defaultToolSearchSchema
	}

	if names != nil {
		names[responsesToolSearchName] = qualifiedFunction{
			kind:      ProjectedToolKindToolSearch,
			namespace: "",
			name:      responsesToolSearchName,
		}
	}

	return Tool{
		Type: string(openAIToolWireTypeFunction),
		Function: ToolFunctionSchema{
			Name:        responsesToolSearchName,
			Description: env.Description,
			Parameters:  parameters,
			Strict:      nil,
		},
		Format: nil,
	}
}

func customToolFromEnvelope(
	env responsesToolEnvelope,
	namespace string,
	namespaceDesc string,
	names map[string]qualifiedFunction,
) (Tool, bool) {
	if env.Name == "" {
		var zero Tool

		return zero, false
	}

	projectedName := ProjectFunctionName(namespace, env.Name)
	description := strings.TrimSpace(namespaceDesc + " " + env.Description)

	parameters := env.Parameters
	if len(parameters) == 0 {
		parameters = env.InputSchema
	}

	// Anthropic-style `type: "custom"` carries a JSON schema and behaves as a
	// normal function tool; OpenAI freeform `type: "custom"` carries no schema
	// and uses `custom_tool_call` / `custom_tool_call_output` with raw text.
	if len(bytes.TrimSpace(parameters)) > 0 {
		if names != nil && namespace != "" {
			names[projectedName] = qualifiedFunction{
				kind:      ProjectedToolKindFunction,
				namespace: namespace,
				name:      env.Name,
			}
		}

		return Tool{
			Type: string(openAIToolWireTypeFunction),
			Function: ToolFunctionSchema{
				Name:        projectedName,
				Description: description,
				Parameters:  parameters,
				Strict:      env.Strict,
			},
			Format: nil,
		}, true
	}

	if names != nil {
		names[projectedName] = qualifiedFunction{
			kind:      ProjectedToolKindCustom,
			namespace: namespace,
			name:      env.Name,
		}
	}

	return Tool{
		Type: string(openAIToolWireTypeFunction),
		Function: ToolFunctionSchema{
			Name:        projectedName,
			Description: description,
			Parameters:  CustomToolInputSchema(),
			Strict:      nil,
		},
		Format: nil,
	}, true
}

// droppedToolLabel returns the reported label for a dropped entry. It is the
// entry's type value only when that value is a recognized tool kind (e.g.
// "web_search", "tool_search"), "unsupported" when the type is present but not
// recognized, or "unnamed" when the entry has no usable type discriminator.
// Unrecognized types clamp to the fixed label so a compatibility warning
// never carries an arbitrary client-supplied string.
func droppedToolLabel(env responsesToolEnvelope) string {
	if env.Type == string(openAIToolWireTypeEmpty) {
		return responsesToolLabelUnnamed
	}

	if knownDroppableToolTypes[env.Type] {
		return env.Type
	}

	return responsesToolLabelUnsupported
}

func namespaceTools(
	env responsesToolEnvelope,
	names map[string]qualifiedFunction,
) ([]Tool, []string) {
	if env.Name == "" || len(env.Tools) == 0 {
		return nil, []string{responsesToolLabelMalformed}
	}

	var tools []Tool
	var dropped []string

	for _, raw := range env.Tools {
		var child responsesToolEnvelope
		if err := json.Unmarshal(raw, &child); err != nil {
			dropped = append(dropped, responsesToolLabelMalformed)

			continue
		}

		if child.Type == string(openAIToolWireTypeCustom) {
			tool, ok := customToolFromEnvelope(child, env.Name, env.Description, names)
			if !ok {
				dropped = append(dropped, responsesToolLabelMalformed)
				continue
			}

			tools = append(tools, tool)
			continue
		}

		if child.Type != string(openAIToolWireTypeFunction) {
			dropped = append(dropped, droppedToolLabel(child))

			continue
		}

		tool := toolFromEnvelope(child)
		name := tool.Function.Name
		if name == "" {
			dropped = append(dropped, responsesToolLabelMalformed)

			continue
		}

		tool.Function.Name = ProjectFunctionName(env.Name, name)
		tool.Function.Description = strings.TrimSpace(
			env.Description + " " + tool.Function.Description,
		)
		if names != nil {
			names[tool.Function.Name] = qualifiedFunction{
				kind:      ProjectedToolKindFunction,
				namespace: env.Name,
				name:      name,
			}
		}

		tools = append(tools, tool)
	}

	return tools, dropped
}

// ResponsesReasoningPart holds one text entry from a Responses `reasoning`
// input item's `summary` or `content` array.
type ResponsesReasoningPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ResponsesInputMessage maps one Responses input item to chat history.
type ResponsesInputMessage struct {
	ID               string                   `json:"id,omitempty"`
	Action           json.RawMessage          `json:"action,omitempty"`
	Type             string                   `json:"type"`
	Role             string                   `json:"role"`
	Author           string                   `json:"author,omitempty"`
	Recipient        string                   `json:"recipient,omitempty"`
	Timestamp        json.RawMessage          `json:"timestamp,omitempty"`
	Content          json.RawMessage          `json:"content"`
	Summary          []ResponsesReasoningPart `json:"summary"`
	EncryptedContent string                   `json:"encrypted_content"`
	Name             string                   `json:"name"`
	Namespace        string                   `json:"namespace"`
	CallID           string                   `json:"call_id"`
	Execution        string                   `json:"execution"`
	Arguments        json.RawMessage          `json:"arguments"`
	Input            string                   `json:"input"`
	Output           json.RawMessage          `json:"output"`
	Tools            json.RawMessage          `json:"tools"`
}

// HasDiscoveredTools reports whether this input item carries dynamically
// discovered tool definitions to merge into the request's tool catalog.
func (item ResponsesInputMessage) HasDiscoveredTools() bool {
	return (item.Type == ResponsesInputTypeToolSearchOutput ||
		item.Type == ResponsesInputTypeAdditionalTools) &&
		len(bytes.TrimSpace(item.Tools)) > 0
}

const (
	assistantRole = "assistant"
	toolRole      = "tool"
)

type customToolInputPayload struct {
	Input string `json:"input"`
}

// ExtractCustomToolInput unwraps the projected `{"input": "..."}` JSON
// arguments emitted by a provider for a freeform custom tool. When the
// arguments are not a JSON object with an "input" string field, it falls
// back to the raw arguments string.
func ExtractCustomToolInput(arguments string) string {
	var parsed customToolInputPayload
	if err := json.Unmarshal([]byte(arguments), &parsed); err == nil && parsed.Input != "" {
		return parsed.Input
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal([]byte(arguments), &rawMap); err == nil {
		if rawInput, ok := rawMap["input"]; ok {
			var str string
			if err := json.Unmarshal(rawInput, &str); err == nil {
				return str
			}
		}
	}

	return arguments
}

// NormalizeToolSearchArguments converts provider function arguments into a
// valid JSON object for a Responses `tool_search_call` item.
func NormalizeToolSearchArguments(arguments string) json.RawMessage {
	trimmed := bytes.TrimSpace([]byte(arguments))
	if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) {
		return append(json.RawMessage(nil), trimmed...)
	}

	return json.RawMessage(`{}`)
}

func decodeArgumentsString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}

	if trimmed[0] == '"' {
		var unquoted string
		if err := json.Unmarshal(trimmed, &unquoted); err == nil {
			return unquoted
		}
	}

	return string(trimmed)
}

// MarshalCustomToolInput wraps freeform text for a function call.
//
// The JSON string preserves the original payload, including line breaks.
//
// Example output for two lines
//
//	{"input":"first\nsecond"}
func MarshalCustomToolInput(input string) string {
	encoded, err := json.Marshal(customToolInputPayload{Input: input})
	if err != nil {
		return "{}"
	}

	return string(encoded)
}

type toolSearchResultSummary struct {
	LoadedTools []string `json:"loaded_tools"`
}

func summarizeToolSearchOutput(rawTools json.RawMessage) json.RawMessage {
	tools, _ := splitTools(rawTools, nil)
	loaded := make([]string, 0, len(tools))

	for _, tool := range tools {
		loaded = append(loaded, tool.Function.Name)
	}

	payload, err := json.Marshal(toolSearchResultSummary{LoadedTools: loaded})
	if err != nil {
		return json.RawMessage(`"{\"loaded_tools\":[]}"`)
	}

	quoted, err := json.Marshal(string(payload))
	if err != nil {
		return json.RawMessage(`"{\"loaded_tools\":[]}"`)
	}

	return quoted
}

// ToolMessage maps a tool call or result to Chat Completions.
func (item ResponsesInputMessage) ToolMessage() (ChatMessage, bool, error) {
	return projectToolMessage(item, nil)
}

func projectToolMessage(
	item ResponsesInputMessage,
	projection *InputProjection,
) (ChatMessage, bool, error) {
	var message ChatMessage

	switch item.Type {
	case string(responsesItemFunctionCall):
		message.Role = assistantRole
		message.ToolCalls = []ToolCall{
			{
				Index: 0,
				ID:    item.CallID,
				Type:  string(openAIToolWireTypeFunction),
				Function: ToolCallFunction{
					Name:      ProjectFunctionName(item.Namespace, item.Name),
					Arguments: decodeArgumentsString(item.Arguments),
				},
			},
		}
	case "function_call_output", ResponsesInputTypeCustomToolCallOutput:
		content, err := projection.normalizeContent(item.Output, "output")
		if err != nil {
			return message, true, err
		}

		// Call-less tool outputs carry injected cross-thread deliveries
		// without a preceding tool call in this conversation. Convert them to
		// user messages so providers do not reject an unmatched tool result.
		if strings.TrimSpace(item.CallID) == "" {
			message.Role = string(adaptercontent.RoleUser)
		} else {
			message.Role = toolRole
			message.ToolCallID = item.CallID
		}

		message.Content = content
	case ResponsesInputTypeCustomToolCall:
		message.Role = assistantRole
		message.ToolCalls = []ToolCall{
			{
				Index: 0,
				ID:    item.CallID,
				Type:  string(openAIToolWireTypeFunction),
				Function: ToolCallFunction{
					Name:      ProjectFunctionName(item.Namespace, item.Name),
					Arguments: MarshalCustomToolInput(item.Input),
				},
			},
		}
	case ResponsesInputTypeToolSearchCall:
		message.Role = assistantRole
		message.ToolCalls = []ToolCall{
			{
				Index: 0,
				ID:    item.CallID,
				Type:  string(openAIToolWireTypeFunction),
				Function: ToolCallFunction{
					Name:      responsesToolSearchName,
					Arguments: decodeArgumentsString(item.Arguments),
				},
			},
		}
	case ResponsesInputTypeToolSearchOutput:
		message.Role = toolRole
		message.ToolCallID = item.CallID
		message.Content = summarizeToolSearchOutput(item.Tools)
	default:
		return message, false, nil
	}

	return message, true, nil
}

// ReasoningMessage maps a Responses `reasoning` input item to an assistant
// ChatMessage carrying plain-text reasoning when summary or content text is
// present, and any Clyde-tagged encrypted replay signature. Foreign
// encrypted-only reasoning items without plain text return false.
func (item ResponsesInputMessage) ReasoningMessage() (ChatMessage, bool) {
	var message ChatMessage
	if item.Type != ResponsesInputTypeReasoning {
		return message, false
	}

	texts := extractReasoningTexts(item.Content)
	if len(texts) == 0 {
		texts = collectReasoningPartTexts(item.Summary)
	}

	origin, signature, hasReplay := adaptercontent.DecodeEncryptedReplay(item.EncryptedContent)
	if len(texts) == 0 && !hasReplay {
		return message, false
	}

	message.Role = assistantRole
	if len(texts) > 0 {
		message.Reasoning = strings.Join(texts, "\n\n")
	}

	if hasReplay {
		message.ReplayParts = append(
			message.ReplayParts,
			adaptercontent.ReplayPart{
				Kind:      adaptercontent.ReplayKindThoughtSignature,
				Body:      "",
				Ref:       "",
				Encrypted: "",
				Origin:    origin,
				Signature: signature,
			},
		)
	}

	return message, true
}

func extractReasoningTexts(raw json.RawMessage) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil
	}

	var parts []ResponsesReasoningPart
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return nil
	}

	return collectReasoningPartTexts(parts)
}

func collectReasoningPartTexts(parts []ResponsesReasoningPart) []string {
	var texts []string

	for _, part := range parts {
		text := strings.TrimSpace(part.Text)
		if text != "" {
			texts = append(texts, text)
		}
	}

	return texts
}
