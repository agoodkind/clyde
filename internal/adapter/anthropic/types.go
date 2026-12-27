package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"goodkind.io/clyde/internal/adapter/anthropic/anthmode"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/mitm/capture"
)

// MaxOutputTokens is the upper bound the adapter requests when the
// caller doesn't pin one. The messages API requires max_tokens; OpenAI's
// API defaults to "model max" which we approximate generously.
const MaxOutputTokens = 8192

// InboundThinking is the closed enum of strategies for the visible thinking
// content block round-trip on the inbound (request-shaping) side. Aliased
// from the leaf [anthmode] package so the parent provider package and the
// [internal/config] package share a single canonical type without an import
// cycle.
type InboundThinking = anthmode.InboundThinking

// Anthropic inbound-thinking strategies. Aliased from [anthmode] so callers
// may continue to use the unqualified `anthropic.InboundThinking*` names.
const (
	InboundThinkingNative      = anthmode.InboundThinkingNative
	InboundThinkingDrop        = anthmode.InboundThinkingDrop
	InboundThinkingPlainText   = anthmode.InboundThinkingPlainText
	InboundThinkingPassthrough = anthmode.InboundThinkingPassthrough
)

// Config carries wire header and body-side values for the messages
// API. Populated from the user's config; callers validate before New.
type Config struct {
	MessagesURL             string
	OAuthAnthropicVersion   string
	BetaHeader              string
	UserAgent               string
	SystemPromptPrefix      string
	StainlessPackageVersion string
	StainlessRuntime        string
	StainlessRuntimeVersion string
	CCVersion               string
	CCEntrypoint            string
	// CaptureStore is the daemon's shared SQLite capture store. The client
	// reads the claude-code wire baseline (current baseline + updated-at)
	// from it at request time to project its outbound wire identity, and
	// records one [capture.Record] per outbound /v1/messages exchange tagged
	// client="adapter.anthropic" so the BYOK egress lands in mitm/capture.db
	// alongside proxied client traffic. There is no compiled-in default; a
	// nil store or a missing baseline makes every /v1/messages request fail
	// with [ErrBaselineMissing] so the adapter can return an
	// operator-actionable HTTP 503 rather than sending a wrong-shaped
	// request.
	CaptureStore *capture.Store
	// StripWireFlags lists capability tokens to drop from the outbound
	// anthropic-beta header, fed from the provider-neutral
	// [adapter].strip_wire_flags config. Empty replays the learned beta set
	// untouched.
	StripWireFlags []string
}

// Client wraps an [http.Client] and an OAuth token source.
type Client struct {
	http            *http.Client
	oauth           OAuthSource
	cfg             Config
	flavorLoader    *WireFlavorsLoader
	modelLines      atomic.Pointer[map[string]string]
	rejectedBetasMu sync.RWMutex
	rejectedBetas   map[string]struct{}
	omittedFields   map[string]struct{}
}

// OAuthSource is the minimum surface anthropic.Client needs from an auth
// manager. The shape matches the generic adapter provider auth boundary so
// provider construction can inject Claude and Codex auth sources the same way.
type OAuthSource interface {
	Token(ctx context.Context) (string, error)
}

// OAuthRefresher extends OAuthSource with an explicit refresh hook for an
// upstream 401. It intentionally matches adapterprovider.AuthRefresher.
type OAuthRefresher interface {
	OAuthSource
	ForceRefresh(ctx context.Context) (string, error)
}

// TokenRejecter marks a token that Anthropic rejected.
type TokenRejecter = authprofile.TokenRejecter

// CacheControl marks a block / tool / system element as a prompt
// cache breakpoint. Omitted entirely when nil; when set, the server
// treats everything up to and including this element as cacheable.
// TTL is optional: empty means 5 minutes; "1h" requires the
// extended-cache-ttl-2025-04-11 beta.
// Scope widens the cache key beyond the current org:
//   - "" (default): session-scoped, per-OAuth-token.
//   - "global": Anthropic-wide shared cache, eligible on accounts
//     that GrowthBook allowlists. Requires the
//     prompt-caching-scope-2026-01-05 beta.
//   - "org": organization-wide. Same beta.
//
// Only set scope when matching the live CLI wire shape; it changes
// the cache key and can mask bugs in breakpoint placement.
type CacheControl struct {
	Type  string `json:"type"`
	TTL   string `json:"ttl,omitempty"`
	Scope string `json:"scope,omitempty"`
}

// SystemBlock is one element of the typed array form of the system
// prompt. The API accepts system as either a plain string or an
// array of typed text blocks. The array form is required when any
// element carries a cache_control marker.
type SystemBlock struct {
	Type         string        `json:"type"` // always "text" today
	Text         string        `json:"text"`
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

const jsonNullLiteral = "null"

var (
	errUnexpectedToolResultContent = errors.New("unexpected tool_result content JSON token")
	errNilSafeguardsTarget         = errors.New(
		"anthropic: Safeguards.UnmarshalJSON on nil pointer",
	)
)

// ToolResultContent stores the content of an Anthropic tool_result block.
// Text-only results marshal as a JSON string; multimodal results marshal as
// a JSON array of typed text and image blocks.
type ToolResultContent struct {
	Text   string
	Blocks []ContentBlock
}

// IsZero reports whether the tool result carries neither text nor blocks.
func (c ToolResultContent) IsZero() bool {
	return c.Text == "" && len(c.Blocks) == 0
}

// MarshalJSON encodes multimodal blocks as an array and text as a string.
func (c ToolResultContent) MarshalJSON() ([]byte, error) {
	if len(c.Blocks) > 0 {
		encoded, err := json.Marshal(c.Blocks)
		if err != nil {
			return nil, fmt.Errorf("marshal anthropic tool_result blocks: %w", err)
		}

		return encoded, nil
	}

	encoded, err := json.Marshal(c.Text)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic tool_result text: %w", err)
	}

	return encoded, nil
}

// UnmarshalJSON decodes either a JSON string or an array of content blocks.
func (c *ToolResultContent) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == jsonNullLiteral {
		*c = ToolResultContent{Text: "", Blocks: nil}

		return nil
	}

	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return fmt.Errorf("unmarshal anthropic tool_result text: %w", err)
		}

		*c = ToolResultContent{Text: text, Blocks: nil}

		return nil
	case '[':
		var blocks []ContentBlock
		if err := json.Unmarshal(trimmed, &blocks); err != nil {
			return fmt.Errorf("unmarshal anthropic tool_result blocks: %w", err)
		}

		*c = ToolResultContent{Text: "", Blocks: blocks}

		return nil
	default:
		return errUnexpectedToolResultContent
	}
}

// ToolUseCaller identifies how a tool_use content block was invoked on
// /v1/messages.
type ToolUseCaller struct {
	Type   string `json:"type"`
	ToolID string `json:"tool_id,omitempty"`
}

// ContentBlock is one element in a message content array or a streamed
// content block start payload subset we reuse for decoding.
//
// Signature carries the opaque per-thinking-block signature Anthropic
// emits via the `signature_delta` SSE event. On replay the wire
// representation must include `"signature":"<value>"` alongside
// `"thinking":"<body>"` so Anthropic's signature validation passes.
//
// Data carries the opaque base64 payload Anthropic emits inline on a
// `redacted_thinking` content block start event. On replay the wire
// representation must include `"data":"<value>"` alongside
// `"type":"redacted_thinking"` so Anthropic's history validation
// passes.
type ContentBlock struct {
	Type           string            `json:"type"`
	Text           string            `json:"text,omitempty"`
	ID             string            `json:"id,omitempty"`
	Name           string            `json:"name,omitempty"`
	Input          json.RawMessage   `json:"input,omitempty"`
	Caller         *ToolUseCaller    `json:"caller,omitempty"`
	ToolUseID      string            `json:"tool_use_id,omitempty"`
	Content        ToolResultContent `json:"content,omitzero"`
	IsError        *bool             `json:"is_error,omitempty"`
	Tool           *Tool             `json:"tool,omitempty"`
	Tools          []Tool            `json:"tools,omitempty"`
	CacheReference string            `json:"cache_reference,omitempty"`
	Source         *ImageSource      `json:"source,omitempty"`
	CacheControl   *CacheControl     `json:"cache_control,omitempty"`
	Thinking       string            `json:"thinking,omitempty"`
	Signature      string            `json:"signature,omitempty"`
	Data           string            `json:"data,omitempty"`
}

// ImageSource describes image bytes or a URL for image content blocks.
type ImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

// Message is one entry in the /v1/messages "messages" array.
type Message struct {
	Role    string         `json:"role"`
	Content []ContentBlock `json:"content"`
}

// UnmarshalJSON is part of Clyde's typed adapter surface.
func (m *Message) UnmarshalJSON(raw []byte) error {
	// UnmarshalJSON is part of Clyde's typed adapter surface.
	type messageWire struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	var wire messageWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("unmarshal anthropic message: %w", err)
	}

	content, err := decodeContentBlocks(wire.Content)
	if err != nil {
		return fmt.Errorf("decode anthropic message content: %w", err)
	}

	m.Role = wire.Role
	m.Content = content

	return nil
}

// MarshalJSON emits a string "content" when there is exactly one text
// block; otherwise it emits a JSON array of blocks. Both shapes are
// accepted by the server; the string form preserves prompt-cache
// behavior for the common plain-text path. When the single block
// carries a CacheControl marker the array shape is forced so the
// marker survives serialization.
func (m Message) MarshalJSON() ([]byte, error) {
	if len(m.Content) == 1 && m.Content[0].Type == "text" && m.Content[0].CacheControl == nil {
		encoded, err := json.Marshal(
			struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			}{
				Role:    m.Role,
				Content: m.Content[0].Text,
			},
		)
		if err != nil {
			return nil, fmt.Errorf("marshal anthropic text message: %w", err)
		}

		return encoded, nil
	}

	encoded, err := json.Marshal(
		struct {
			Role    string         `json:"role"`
			Content []ContentBlock `json:"content"`
		}{
			Role:    m.Role,
			Content: m.Content,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic block message: %w", err)
	}

	return encoded, nil
}

// Tool is the wire shape for the tools array on /v1/messages.
type Tool struct {
	Type                string          `json:"type,omitempty"`
	Name                string          `json:"name"`
	Description         string          `json:"description,omitempty"`
	InputSchema         json.RawMessage `json:"input_schema,omitempty"`
	CacheControl        *CacheControl   `json:"cache_control,omitempty"`
	DeferLoading        *bool           `json:"defer_loading,omitempty"`
	EagerInputStreaming *bool           `json:"eager_input_streaming,omitempty"`
	Model               string          `json:"model,omitempty"`
	MaxUses             *int            `json:"max_uses,omitempty"`
}

// ToolChoice selects how the model may use tools.
type ToolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse bool   `json:"disable_parallel_tool_use,omitempty"`
}

// MetadataUserID is the typed payload claude-cli serializes into
// metadata.user_id. The wire form is a JSON string (the inner object
// is JSON-encoded twice). Mirrors the captured shape in
// research/claude-code/snapshots/latest/reference.toml.
type MetadataUserID struct {
	DeviceID    string `json:"device_id"`
	AccountUUID string `json:"account_uuid"`
	SessionID   string `json:"session_id"`
}

// RequestMetadata is the metadata.* block on /v1/messages.
type RequestMetadata struct {
	UserID string `json:"user_id"`
}

// ContextManagementEdit is one edit instruction. Only
// clear_thinking_20251015 is observed today.
type ContextManagementEdit struct {
	Type string `json:"type"`
	Keep string `json:"keep,omitempty"`
}

// ContextManagement carries the context_management block.
type ContextManagement struct {
	Edits []ContextManagementEdit `json:"edits,omitempty"`
}

// DataFlow stores per-request lineage and connector state on /v1/messages.
// Session, Edges, DerivedFrom, and Connectors store partially opaque
// Anthropic wire payloads preserved verbatim at the wire boundary.
type DataFlow struct {
	Session            json.RawMessage `json:"session,omitempty"`
	Complete           *bool           `json:"complete,omitempty"`
	PreviousMessageIDs []string        `json:"previous_message_ids"`
	Edges              json.RawMessage `json:"edges,omitempty"`
	DerivedFrom        json.RawMessage `json:"derived_from,omitempty"`
	Connectors         json.RawMessage `json:"connectors,omitempty"`
}

// MarshalJSON encodes DataFlow and emits an empty JSON array when
// PreviousMessageIDs is nil so empty previous_message_ids arrays round-trip
// cleanly on the wire.
func (d DataFlow) MarshalJSON() ([]byte, error) {
	type alias DataFlow
	out := alias(d)
	if out.PreviousMessageIDs == nil {
		out.PreviousMessageIDs = []string{}
	}

	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic data_flow: %w", err)
	}

	return encoded, nil
}

// Diagnostics stores per-request diagnostic linkage on /v1/messages.
// PreviousMessageID omits the omitempty tag so an explicit null is emitted
// for new threads when Diagnostics is present.
type Diagnostics struct {
	PreviousMessageID *string `json:"previous_message_id"`
}

// Safeguards is an opaque JSON payload for Anthropic's server-side dangerous
// tool review contract on /v1/messages. Preserved verbatim at the wire
// boundary and omitted when empty.
type Safeguards json.RawMessage

// MarshalJSON returns s as the JSON encoding of s.
func (s Safeguards) MarshalJSON() ([]byte, error) {
	if len(s) == 0 {
		return []byte(jsonNullLiteral), nil
	}

	encoded, err := json.RawMessage(s).MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic safeguards: %w", err)
	}

	return encoded, nil
}

// UnmarshalJSON sets *s to a copy of data.
func (s *Safeguards) UnmarshalJSON(data []byte) error {
	if s == nil {
		return errNilSafeguardsTarget
	}

	var raw json.RawMessage
	if err := raw.UnmarshalJSON(data); err != nil {
		return fmt.Errorf("unmarshal anthropic safeguards: %w", err)
	}

	*s = Safeguards(raw)

	return nil
}

// Thread stores conversation thread linkage on /v1/messages.
type Thread struct {
	Type              string `json:"type,omitempty"`
	PreviousMessageID string `json:"previous_message_id,omitempty"`
}

// RequestMetadataHeaders stores per-request correlation, routing, agent, and
// compaction headers emitted on outbound /v1/messages requests. Not serialized
// into the JSON body.
type RequestMetadataHeaders struct {
	ClientRequestID        string
	PromptID               string
	RequestClass           string
	FirstPartyRequestClass string
	DispatchID             string
	RoutingHint            string
	UsageLimit             string
	AgentID                string
	AgentType              string
	ParentAgentID          string
	PrevToolDurations      string
	Compaction             string
	ContextCompacted       string
}

// ExtractRequestMetadataHeaders extracts supported Anthropic per-request
// metadata headers from an inbound HTTP header map. Returns nil when none of
// the metadata headers are present.
func ExtractRequestMetadataHeaders(headers http.Header) *RequestMetadataHeaders {
	if len(headers) == 0 {
		return nil
	}

	firstNonEmpty := func(names ...string) string {
		for _, name := range names {
			if value := strings.TrimSpace(headers.Get(name)); value != "" {
				return value
			}
		}

		return ""
	}

	meta := &RequestMetadataHeaders{
		ClientRequestID:        strings.TrimSpace(headers.Get("X-Client-Request-Id")),
		PromptID:               strings.TrimSpace(headers.Get("X-Claude-Code-Prompt-Id")),
		RequestClass:           strings.TrimSpace(headers.Get("X-Claude-Code-Request-Class")),
		FirstPartyRequestClass: strings.TrimSpace(headers.Get("X-Claude-1p-Request-Class")),
		DispatchID:             strings.TrimSpace(headers.Get("Anthropic-Dispatch-Id")),
		RoutingHint:            strings.TrimSpace(headers.Get("Anthropic-Routing-Hint")),
		UsageLimit:             strings.TrimSpace(headers.Get("Anthropic-Usage-Limit")),
		AgentID:                strings.TrimSpace(headers.Get("X-Claude-Code-Agent-Id")),
		AgentType:              strings.TrimSpace(headers.Get("X-Claude-Code-Agent-Type")),
		ParentAgentID:          strings.TrimSpace(headers.Get("X-Claude-Code-Parent-Agent-Id")),
		PrevToolDurations:      strings.TrimSpace(headers.Get("X-Claude-Code-Prev-Tool-Durations")),
		Compaction: firstNonEmpty(
			"X-Claude-Code-Compaction",
			"X-Cc-Compaction-Request",
		),
		ContextCompacted: firstNonEmpty(
			"X-Claude-Code-Context-Compacted",
			"X-Cc-Context-Compacted",
		),
	}

	var empty RequestMetadataHeaders
	if *meta == empty {
		return nil
	}

	return meta
}

// Request is the subset of the /v1/messages body we generate.
// System and SystemBlocks are mutually exclusive on the wire; the
// custom MarshalJSON emits SystemBlocks as "system":[...] when
// populated, otherwise falls back to the plain string form for
// back-compat. Callers building typed system blocks should set
// SystemBlocks and leave System empty.
type Request struct {
	Model        string        `json:"model"`
	System       string        `json:"system,omitempty"`
	SystemBlocks []SystemBlock `json:"-"`
	Messages     []Message     `json:"messages"`
	MaxTokens    int           `json:"max_tokens"`
	Stream       bool          `json:"stream"`
	// Temperature, TopP, and StopSequences carry the caller's sampling
	// and stop-sequence knobs. They are additive and present-only: the
	// builder sets them only when the client sent the corresponding
	// OpenAI field, so an absent field emits no wire key and the request
	// stays byte-identical to a request that never set sampling.
	// Temperature is clamped to Anthropic's accepted [0,1] range by the
	// builder; TopP shares the [0,1] range on both sides and passes
	// through as-is.
	Temperature   *float64      `json:"temperature,omitempty"`
	TopP          *float64      `json:"top_p,omitempty"`
	StopSequences []string      `json:"stop_sequences,omitempty"`
	OutputConfig  *OutputConfig `json:"output_config,omitempty"`
	// Thinking selects extended thinking. Three shapes are accepted
	// by the API: {type:"adaptive"} (no budget), {type:"enabled",
	// budget_tokens:N}, and {type:"disabled"}. Adaptive thinking is
	// rejected on haiku-4-5 with
	// `400 adaptive thinking is not supported on this model`;
	// enabled requires `max_tokens > budget_tokens`.
	Thinking          *Thinking          `json:"thinking,omitempty"`
	Tools             []Tool             `json:"tools,omitempty"`
	ToolChoice        *ToolChoice        `json:"tool_choice,omitempty"`
	Metadata          *RequestMetadata   `json:"metadata,omitempty"`
	ContextManagement *ContextManagement `json:"context_management,omitempty"`
	DataFlow          *DataFlow          `json:"data_flow,omitempty"`
	Diagnostics       *Diagnostics       `json:"diagnostics,omitempty"`
	Safeguards        Safeguards         `json:"safeguards,omitempty"`
	Thread            *Thread            `json:"thread,omitempty"`
	// OnHeaders receives the raw response headers on successful 200 responses.
	// The callback executes during do() after the /v1/messages request is
	// committed and before status-specific processing.
	OnHeaders func(http.Header) `json:"-"`
	// FeatureVector carries the resolved request features used for
	// learned wire flavor matching. Not serialized.
	FeatureVector WireFlavorFeatureVector `json:"-"`
	// RequestHeaders carries per-request metadata headers emitted on the
	// outbound /v1/messages HTTP request. Not serialized.
	RequestHeaders *RequestMetadataHeaders `json:"-"`
}

// UnmarshalJSON is part of Clyde's typed adapter surface.
func (r *Request) UnmarshalJSON(raw []byte) error {
	// UnmarshalJSON is part of Clyde's typed adapter surface.
	type requestWire struct {
		Model             string             `json:"model"`
		System            json.RawMessage    `json:"system"`
		Messages          []Message          `json:"messages"`
		MaxTokens         int                `json:"max_tokens"`
		Stream            bool               `json:"stream"`
		Temperature       *float64           `json:"temperature,omitempty"`
		TopP              *float64           `json:"top_p,omitempty"`
		StopSequences     []string           `json:"stop_sequences,omitempty"`
		OutputConfig      *OutputConfig      `json:"output_config,omitempty"`
		Thinking          *Thinking          `json:"thinking,omitempty"`
		Tools             []Tool             `json:"tools,omitempty"`
		ToolChoice        *ToolChoice        `json:"tool_choice,omitempty"`
		Metadata          *RequestMetadata   `json:"metadata,omitempty"`
		ContextManagement *ContextManagement `json:"context_management,omitempty"`
		DataFlow          *DataFlow          `json:"data_flow,omitempty"`
		Diagnostics       *Diagnostics       `json:"diagnostics,omitempty"`
		Safeguards        Safeguards         `json:"safeguards,omitempty"`
		Thread            *Thread            `json:"thread,omitempty"`
	}
	var wire requestWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("unmarshal anthropic request: %w", err)
	}

	system, blocks, err := decodeSystemPrompt(wire.System)
	if err != nil {
		return fmt.Errorf("decode anthropic system prompt: %w", err)
	}

	r.Model = wire.Model
	r.System = system
	r.SystemBlocks = blocks
	r.Messages = wire.Messages
	r.MaxTokens = wire.MaxTokens
	r.Stream = wire.Stream
	r.Temperature = wire.Temperature
	r.TopP = wire.TopP
	r.StopSequences = wire.StopSequences
	r.OutputConfig = wire.OutputConfig
	r.Thinking = wire.Thinking
	r.Tools = wire.Tools
	r.ToolChoice = wire.ToolChoice
	r.Metadata = wire.Metadata
	r.ContextManagement = wire.ContextManagement
	r.DataFlow = wire.DataFlow
	r.Diagnostics = wire.Diagnostics
	r.Safeguards = wire.Safeguards
	r.Thread = wire.Thread

	return nil
}

// MarshalJSON emits SystemBlocks as an array under "system" when
// present so typed blocks with cache_control markers land on the
// wire. Falls back to the plain string form otherwise.
func (r Request) MarshalJSON() ([]byte, error) {
	type alias Request
	base := alias(r)
	base.SystemBlocks = nil
	if len(r.SystemBlocks) == 0 {
		encoded, err := json.Marshal(base)
		if err != nil {
			return nil, fmt.Errorf("marshal anthropic request: %w", err)
		}

		return encoded, nil
	}

	// SystemBlocks wins. Clear the string form on the wire so we do
	// not double-emit system.
	base.System = ""
	encoded, err := json.Marshal(base)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic request without system blocks: %w", err)
	}

	// Splice "system":<blocks> into the encoded object. This is
	// cheaper than a second struct definition mirroring every field.
	blocks, err := json.Marshal(r.SystemBlocks)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic system blocks: %w", err)
	}

	insertion := []byte(`"system":` + string(blocks) + `,`)
	// Insert just after the opening brace.
	if len(encoded) < 2 || encoded[0] != '{' {
		return nil, fmt.Errorf("anthropic: marshaled request is not a JSON object: %q", encoded)
	}

	out := make([]byte, 0, len(encoded))
	out = append(out, '{')
	out = append(out, insertion...)
	out = append(out, encoded[1:]...)

	return out, nil
}

// OutputConfig is the wire shape that wraps effort and other per-request
// output knobs. Effort must nest under this object for the server to accept
// it when the beta header allows effort.
type OutputConfig struct {
	// Effort is a provider-owned tier validated by an exact model profile or
	// passed through unchanged for wildcard models.
	Effort string `json:"effort,omitempty"`
	// Format stores Anthropic's structured JSON schema output configuration
	// verbatim at the wire boundary.
	Format json.RawMessage `json:"format,omitempty"`
}

// Thinking is the optional extended-thinking knob. BudgetTokens uses
// `omitempty` so the adaptive shape doesn't serialize a stray
// `"budget_tokens":0` (which the API rejects).
type Thinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
	Display      string `json:"display,omitempty"`
}

// Usage stores the token counts from a Messages response.
// CacheCreationInputTokens counts input tokens this request wrote to the
// prompt cache. CacheReadInputTokens counts input tokens the request read
// from the cache. Both counts are zero when prompt caching is off.
//
// CacheCountsReported is true when message_start sends both cache counts as
// numbers. ThinkingTokens stores message_delta
// usage.output_tokens_details.thinking_tokens and is nil when the upstream
// omits that count.
type Usage struct {
	InputTokens              int
	OutputTokens             int
	CacheCreationInputTokens int
	CacheReadInputTokens     int
	CacheCountsReported      bool
	ThinkingTokens           *int
}

// Sink receives a single text delta chunk during streaming. Empty
// chunks are skipped.
type Sink func(delta string) error

// StreamEvent is a decoded streaming signal from /v1/messages SSE,
// modelled as a sealed sum type. Each variant struct carries only the
// fields its kind needs, so consumers type-switch on the value rather
// than reading a discriminator string and inspecting union fields. The
// sealed marker method ensures only this package can introduce new
// variants, keeping the union closed at the package boundary.
//
// Variants:
//   - [StreamTextDelta]            assistant visible text delta.
//   - [StreamThinkingStart]        thinking content block open.
//   - [StreamThinkingDelta]        thinking content text delta.
//   - [StreamThinkingSignature]    per-thinking-block signature delta.
//   - [StreamRedactedThinking]     redacted_thinking content block; Data
//     carries the opaque base64 payload Anthropic emits inline on the
//     start event. There is no separate delta or close-side payload.
//   - [StreamToolUseStart]         tool_use content block open.
//   - [StreamToolUseArgDelta]      tool_use partial JSON arguments.
//   - [StreamToolUseStop]          tool_use content block close.
//   - [StreamStop]                 terminal message stop with stop reason.
type StreamEvent interface {
	isStreamEvent()
}

// StreamTextDelta is an assistant visible text delta carrying one chunk
// of streaming output for the text content block at BlockIndex.
type StreamTextDelta struct {
	BlockIndex int
	Text       string
}

func (StreamTextDelta) isStreamEvent() {}

// StreamThinkingStart marks the open of a thinking content block.
// No text accompanies the open event; subsequent [StreamThinkingDelta]
// events carry the body.
type StreamThinkingStart struct {
	BlockIndex int
}

func (StreamThinkingStart) isStreamEvent() {}

// StreamThinkingDelta carries one chunk of streaming thinking content
// for the thinking content block at BlockIndex.
type StreamThinkingDelta struct {
	BlockIndex int
	Text       string
}

func (StreamThinkingDelta) isStreamEvent() {}

// StreamThinkingSignature carries the opaque per-thinking-block
// signature value emitted by Anthropic's signature_delta event.
type StreamThinkingSignature struct {
	BlockIndex int
	Signature  string
}

func (StreamThinkingSignature) isStreamEvent() {}

// StreamRedactedThinking carries a complete redacted_thinking content
// block. Anthropic emits the opaque payload inline on the start event,
// so the parser surfaces one event per block. Data is the opaque base64
// payload; the close event arrives separately as a content_block_stop.
type StreamRedactedThinking struct {
	BlockIndex int
	Data       string
}

func (StreamRedactedThinking) isStreamEvent() {}

// StreamToolUseStart marks the open of a tool_use content block. The
// caller pairs ToolUseID and ToolUseName with later argument deltas
// keyed by BlockIndex.
type StreamToolUseStart struct {
	BlockIndex  int
	ToolUseID   string
	ToolUseName string
}

func (StreamToolUseStart) isStreamEvent() {}

// StreamToolUseArgDelta carries one chunk of partial JSON for the
// tool_use content block at BlockIndex.
type StreamToolUseArgDelta struct {
	BlockIndex  int
	PartialJSON string
}

func (StreamToolUseArgDelta) isStreamEvent() {}

// StreamToolUseStop marks the close of the tool_use content block at
// BlockIndex.
type StreamToolUseStop struct {
	BlockIndex int
}

func (StreamToolUseStop) isStreamEvent() {}

// StreamStop is the terminal message stop event. StopReason carries the
// upstream's reported reason (for example "end_turn", "tool_use").
type StreamStop struct {
	StopReason string
}

func (StreamStop) isStreamEvent() {}

// EventSink receives structured stream events.
type EventSink func(StreamEvent) error

// Result is the aggregated outcome of a non-streaming call.
type Result struct {
	Text  string
	Usage Usage
	Stop  string
}

// MessageResponse is part of Clyde's typed adapter surface.
type MessageResponse struct {
	// MessageResponse is part of Clyde's typed adapter surface.
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Content      []ContentBlock `json:"content"`
	Model        string         `json:"model"`
	StopReason   string         `json:"stop_reason,omitempty"`
	StopSequence string         `json:"stop_sequence,omitempty"`
	Usage        ResponseUsage  `json:"usage"`
}

// ResponseUsage is part of Clyde's typed adapter surface.
type ResponseUsage struct {
	// ResponseUsage is part of Clyde's typed adapter surface.
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
}

// ErrorEnvelope is part of Clyde's typed adapter surface.
type ErrorEnvelope struct {
	// ErrorEnvelope is part of Clyde's typed adapter surface.
	Type  string      `json:"type"`
	Error ErrorDetail `json:"error"`
}

// ErrorDetail is part of Clyde's typed adapter surface.
type ErrorDetail struct {
	// ErrorDetail is part of Clyde's typed adapter surface.
	Type    string `json:"type"`
	Message string `json:"message"`
}

// CountTokensResponse is part of Clyde's typed adapter surface.
type CountTokensResponse struct {
	// CountTokensResponse is part of Clyde's typed adapter surface.
	InputTokens int `json:"input_tokens"`
}

func decodeContentBlocks(raw json.RawMessage) ([]ContentBlock, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == jsonNullLiteral {
		return nil, nil
	}

	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			slog.Warn(
				"adapter.anthropic.types.text_content_block_unmarshal_failed",
				"concern",
				"adapter.providers.anthropic.request",
				"err",
				err,
			)

			return nil, fmt.Errorf("unmarshal anthropic text content block: %w", err)
		}

		return []ContentBlock{
			{
				Type:           "text",
				Text:           text,
				ID:             "",
				Name:           "",
				Input:          nil,
				Caller:         nil,
				ToolUseID:      "",
				Content:        ToolResultContent{Text: "", Blocks: nil},
				IsError:        nil,
				Tool:           nil,
				Tools:          nil,
				CacheReference: "",
				Source:         nil,
				CacheControl:   nil,
				Thinking:       "",
				Signature:      "",
				Data:           "",
			},
		}, nil
	}

	if trimmed[0] == '[' {
		var blocks []ContentBlock
		if err := json.Unmarshal(raw, &blocks); err != nil {
			return nil, fmt.Errorf("unmarshal anthropic content blocks: %w", err)
		}

		for i := range blocks {
			if strings.TrimSpace(blocks[i].Type) == "" {
				blocks[i].Type = "text"
			}
		}

		return blocks, nil
	}

	return nil, fmt.Errorf("anthropic: content must be a string or array")
}

func decodeSystemPrompt(raw json.RawMessage) (string, []SystemBlock, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", nil, nil
	}

	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			slog.Warn(
				"adapter.anthropic.types.system_text_unmarshal_failed",
				"concern",
				"adapter.providers.anthropic.request",
				"err",
				err,
			)

			return "", nil, fmt.Errorf("unmarshal anthropic system text: %w", err)
		}

		return text, nil, nil
	}

	if trimmed[0] == '[' {
		var blocks []SystemBlock
		if err := json.Unmarshal(raw, &blocks); err != nil {
			return "", nil, fmt.Errorf("unmarshal anthropic system blocks: %w", err)
		}

		for i := range blocks {
			if strings.TrimSpace(blocks[i].Type) == "" {
				blocks[i].Type = "text"
			}
		}

		return "", blocks, nil
	}

	return "", nil, fmt.Errorf("anthropic: system must be a string or array")
}
