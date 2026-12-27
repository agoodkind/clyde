// Package conversation defines the generic model Clyde uses for provider-owned
// conversation artifacts.
package conversation

import (
	"encoding/json"
	"fmt"
	"time"

	"goodkind.io/clyde/internal/providerid"
)

// Provider identifies the raw tool that owns a conversation artifact.
type Provider = providerid.Provider

const (
	// ProviderClaude identifies Claude Code transcript JSONL artifacts.
	ProviderClaude Provider = providerid.ProviderClaude
	// ProviderCodex identifies Codex rollout JSONL artifacts.
	ProviderCodex Provider = providerid.ProviderCodex
	// ProviderArtifact identifies an artifact whose native id was missing.
	ProviderArtifact Provider = providerid.ProviderArtifact
	// ProviderCursor identifies Cursor conversation artifacts.
	ProviderCursor Provider = providerid.ProviderCursor
	// ProviderZed identifies Zed thread artifacts.
	ProviderZed Provider = providerid.ProviderZed
	// ProviderCopilot identifies standalone GitHub Copilot CLI event logs.
	ProviderCopilot Provider = providerid.ProviderCopilot
	// ProviderGemini identifies Gemini and Antigravity conversation artifacts.
	ProviderGemini Provider = providerid.ProviderGemini
)

// Record is a derived index row for one raw provider conversation.
type Record struct {
	ID       string   `json:"id"`
	Provider Provider `json:"provider"`
	NativeID string   `json:"native_id"`
	Selector string   `json:"selector,omitempty"`
	Lineage  *Lineage `json:"lineage,omitempty"`
	Origin   Origin   `json:"origin,omitempty"`
	Title    string   `json:"title"`
	// TitleUncertain marks a provisional title produced before the scan has read a
	// qualifying first user message. The message may not be complete yet, or an
	// earlier record may have been unreadable. A later scan may replace the title.
	//
	// It is daemon-local today. The control server's wire record carries no such
	// field, so a CLI or MCP listing reads back a record with it cleared; carrying
	// it to those surfaces needs a wire field and is not done here.
	TitleUncertain bool      `json:"title_uncertain,omitempty"`
	WorkspaceRoot  string    `json:"workspace_root"`
	ArtifactPath   string    `json:"artifact_path"`
	ArtifactKind   string    `json:"artifact_kind"`
	Model          string    `json:"model"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	SizeBytes      int64     `json:"size_bytes"`
	Archived       bool      `json:"archived"`
	// LatestRequestID is the provider request id of the conversation's most
	// recent turn, when the artifact header the scan already reads carries one.
	// It makes that one id resolvable straight from the index; every earlier
	// request in the same conversation resolves through the provider's live
	// lookup instead. Empty when the provider records no request id in its
	// header.
	LatestRequestID string `json:"latest_request_id,omitempty"`
}

// StampedRecord pairs an index record with the artifact stamp used by the
// latest cache refresh.
type StampedRecord struct {
	Record Record
	Stamp  FileStamp
}

// UnmarshalJSON decodes provider labels while keeping Provider enum-backed in
// memory. A cache written before origin classification carries no origin key, so
// the field decodes to [OriginUnspecified] instead of failing; the index re-parses
// such a cache once (see cacheFormatVersion) to fill it in.
func (record *Record) UnmarshalJSON(data []byte) error {
	type recordWire struct {
		ID              string          `json:"id"`
		Provider        json.RawMessage `json:"provider"`
		NativeID        string          `json:"native_id"`
		Selector        string          `json:"selector"`
		Lineage         *Lineage        `json:"lineage"`
		Origin          Origin          `json:"origin"`
		Title           string          `json:"title"`
		TitleUncertain  bool            `json:"title_uncertain"`
		WorkspaceRoot   string          `json:"workspace_root"`
		ArtifactPath    string          `json:"artifact_path"`
		ArtifactKind    string          `json:"artifact_kind"`
		Model           string          `json:"model"`
		CreatedAt       time.Time       `json:"created_at"`
		UpdatedAt       time.Time       `json:"updated_at"`
		SizeBytes       int64           `json:"size_bytes"`
		Archived        bool            `json:"archived"`
		LatestRequestID string          `json:"latest_request_id"`
	}
	var wire recordWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return fmt.Errorf("decode conversation record: %w", err)
	}

	provider, err := decodeRecordProvider(wire.Provider)
	if err != nil {
		return err
	}

	*record = Record{
		ID:              wire.ID,
		Provider:        provider,
		NativeID:        wire.NativeID,
		Selector:        wire.Selector,
		Lineage:         wire.Lineage,
		Origin:          wire.Origin,
		Title:           wire.Title,
		TitleUncertain:  wire.TitleUncertain,
		WorkspaceRoot:   wire.WorkspaceRoot,
		ArtifactPath:    wire.ArtifactPath,
		ArtifactKind:    wire.ArtifactKind,
		Model:           wire.Model,
		CreatedAt:       wire.CreatedAt,
		UpdatedAt:       wire.UpdatedAt,
		SizeBytes:       wire.SizeBytes,
		Archived:        wire.Archived,
		LatestRequestID: wire.LatestRequestID,
	}

	return nil
}

func decodeRecordProvider(data json.RawMessage) (Provider, error) {
	if len(data) == 0 {
		return providerid.ProviderUnspecified, nil
	}

	var rawLabel string
	if err := json.Unmarshal(data, &rawLabel); err == nil {
		provider, ok := providerid.Parse(rawLabel)
		if !ok {
			return providerid.ProviderUnspecified, fmt.Errorf(
				"parse conversation provider %q",
				rawLabel,
			)
		}

		return provider, nil
	}

	var rawValue uint8
	if err := json.Unmarshal(data, &rawValue); err == nil {
		provider := providerid.Provider(rawValue)
		if !provider.Valid() {
			return providerid.ProviderUnspecified, fmt.Errorf(
				"parse conversation provider enum value %d",
				rawValue,
			)
		}

		return provider, nil
	}

	return providerid.ProviderUnspecified, fmt.Errorf("decode conversation provider")
}

// ExportFormat selects the serialized transcript representation.
type ExportFormat string

const (
	// ExportFormatMarkdown renders Markdown.
	ExportFormatMarkdown ExportFormat = "markdown"
	// ExportFormatHTML renders HTML.
	ExportFormatHTML ExportFormat = "html"
	// ExportFormatJSON renders JSON.
	ExportFormatJSON ExportFormat = "json"
	// ExportFormatPlainText renders plain text.
	ExportFormatPlainText ExportFormat = "plain_text"
)

// WhitespaceMode controls post-render whitespace reduction.
type WhitespaceMode string

const (
	// WhitespacePreserve leaves rendered output untouched.
	WhitespacePreserve WhitespaceMode = "preserve"
	// WhitespaceTidy trims trailing line whitespace while preserving blank lines.
	WhitespaceTidy WhitespaceMode = "tidy"
	// WhitespaceCompact collapses repeated blank lines.
	WhitespaceCompact WhitespaceMode = "compact"
	// WhitespaceDense drops blank lines outside fenced code blocks.
	WhitespaceDense WhitespaceMode = "dense"
)

// CompactionExportOptions configures segment-aware export behavior.
type CompactionExportOptions struct {
	IncludeSelector string
	FullHistory     bool
}

// ExportOptions configures transcript export. Content names the content kinds
// to render; the export selects nothing implicitly.
type ExportOptions struct {
	Format       ExportFormat
	HistoryStart int
	// Roles restricts visible messages before LastN counts them.
	Roles []string
	LastN int
	// MaxLines keeps only the last N rendered lines. Zero leaves the output
	// uncapped. It runs after whitespace compression so the cap counts real
	// content lines.
	MaxLines int
	// MaxTokens is a human-friendly size string (for example "200k") that caps
	// the rendered body to a token budget. Empty leaves the output uncapped.
	// Local CLI and daemon export apply it after render. Export itself ignores it.
	MaxTokens string
	// TokenModel overrides the model whose tokenizer counts MaxTokens. Empty
	// derives the tokenizer from the conversation's provider and model.
	TokenModel string
	Whitespace WhitespaceMode
	Content    ContentKindSet
	Compaction CompactionExportOptions
}
