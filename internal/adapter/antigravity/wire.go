package antigravity

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// GenerateContentRequest contains the Gemini input and generation options.
type GenerateContentRequest struct {
	reports           []reportPosition
	SystemInstruction *content         `json:"systemInstruction,omitempty"`
	Contents          []content        `json:"contents"`
	Tools             []tool           `json:"tools,omitempty"`
	ToolConfig        *toolConfig      `json:"toolConfig,omitempty"`
	GenerationConfig  generationConfig `json:"generationConfig,omitzero"`
}

// CodeAssistEnvelope wraps a Gemini request in the Code Assist wire format.
type CodeAssistEnvelope struct {
	Model       string            `json:"model"`
	Project     string            `json:"project"`
	UserAgent   string            `json:"userAgent"`
	RequestType string            `json:"requestType"`
	RequestID   string            `json:"requestId"`
	Request     CodeAssistRequest `json:"request"`
}

// CodeAssistRequest adds the Code Assist session identifier and optional CLI
// telemetry labels to the Gemini body.
type CodeAssistRequest struct {
	GenerateContentRequest

	SessionID         string            `json:"sessionId"`
	Labels            *CodeAssistLabels `json:"labels,omitempty"`
	ContinuationToken string            `json:"continuationToken,omitempty"`
}

// CodeAssistLabels stores CLI-compatible request labels inside
// CodeAssistRequest.
type CodeAssistLabels struct {
	CascadeID              string `json:"cascade_id,omitempty"`
	RootCascadeID          string `json:"root_cascade_id,omitempty"`
	ParentCascadeID        string `json:"parent_cascade_id,omitempty"`
	InboundEdges           string `json:"inbound_edges,omitempty"`
	SubagentType           string `json:"subagent_type,omitempty"`
	TrajectoryID           string `json:"trajectory_id,omitempty"`
	LastExecutionID        string `json:"last_execution_id,omitempty"`
	LastStepIndex          string `json:"last_step_index,omitempty"`
	RequestID              string `json:"request_id,omitempty"`
	PromptCacheKeepAlive   string `json:"prompt_cache_keep_alive,omitempty"`
	ModelEnum              string `json:"model_enum,omitempty"`
	TrajectorySource       string `json:"trajectory_source,omitempty"`
	UsedClaude             string `json:"used_claude,omitempty"`
	UsedClaudeConservative string `json:"used_claude_conservative,omitempty"`
	UsedNonGeminiModel     string `json:"used_non_gemini_model,omitempty"`
}

type content struct {
	Role  messageRole `json:"role,omitempty"`
	Parts []part      `json:"parts"`
}

type part struct {
	Text             *string           `json:"text,omitempty"`
	Thought          bool              `json:"thought,omitempty"`
	InlineData       *inlineData       `json:"inlineData,omitempty"`
	FunctionCall     *functionCall     `json:"functionCall,omitempty"`
	FunctionResponse *functionResponse `json:"functionResponse,omitempty"`
	ThoughtSignature string            `json:"thoughtSignature,omitempty"`
}

type inlineData struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

type functionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"` // The caller defines the argument schema.
}

type functionResponse struct {
	ID       string                      `json:"id"`
	Name     string                      `json:"name"`
	Response functionOutput              `json:"response"`
	Parts    []functionResponseMediaPart `json:"parts,omitempty"`
}

type functionResponseMediaPart struct {
	InlineData *inlineData `json:"inlineData,omitempty"`
}

type functionOutput struct {
	Output string `json:"output"`
}

// googleSearchTool serializes to the empty JSON object `{}` required by the
// Gemini Code Assist API contract for built-in Google Search grounding.
type googleSearchTool struct {
	enabled bool
}

func newGoogleSearchTool() *googleSearchTool {
	return &googleSearchTool{enabled: true}
}

// MarshalJSON encodes the Gemini Code Assist googleSearch tool object.
//
// When enabled, the wire format is an empty JSON object required by the
// Gemini GenerateContent schema. Disabled values serialize as JSON null.
//
// Example JSON containing an enabled googleSearch entry:
//
//	{"googleSearch":{}}
//
// Results:
//   - encoded: JSON bytes for the googleSearch value.
//   - error: always nil.
func (g googleSearchTool) MarshalJSON() ([]byte, error) {
	if !g.enabled {
		return []byte("null"), nil
	}

	return []byte("{}"), nil
}

type tool struct {
	FunctionDeclarations []declaration     `json:"functionDeclarations,omitempty"`
	GoogleSearch         *googleSearchTool `json:"googleSearch,omitempty"`
}

type declaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"` // Gemini OpenAPI tool schema.
}

type toolConfig struct {
	Calling callingConfig `json:"functionCallingConfig"`
}

type callingConfig struct {
	Mode  string   `json:"mode"`
	Names []string `json:"allowedFunctionNames,omitempty"`
}

type generationConfig struct {
	MaxOutputTokens  *int            `json:"maxOutputTokens,omitempty"`
	StopSequences    []string        `json:"stopSequences,omitempty"`
	Temperature      *float64        `json:"temperature,omitempty"`
	TopP             *float64        `json:"topP,omitempty"`
	ResponseMIMEType string          `json:"responseMimeType,omitempty"`
	ResponseSchema   json.RawMessage `json:"responseJsonSchema,omitempty"` // Caller-defined JSON Schema.
	Thinking         *thinkingConfig `json:"thinkingConfig,omitempty"`
}

type thinkingLevelValue string

func (value thinkingLevelValue) MarshalJSON() ([]byte, error) {
	trimmed := strings.TrimSpace(string(value))
	if numeric, err := strconv.Atoi(trimmed); err == nil {
		encoded, marshalErr := json.Marshal(numeric)
		if marshalErr != nil {
			return nil, fmt.Errorf("marshal numeric thinking level: %w", marshalErr)
		}

		return encoded, nil
	}

	encoded, err := json.Marshal(trimmed)
	if err != nil {
		return nil, fmt.Errorf("marshal thinking level: %w", err)
	}

	return encoded, nil
}

type thinkingConfig struct {
	Level           thinkingLevelValue `json:"thinkingLevel,omitempty"`
	Budget          int                `json:"thinkingBudget,omitempty"`
	IncludeThoughts bool               `json:"includeThoughts"`
}
