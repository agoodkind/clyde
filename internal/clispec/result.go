package clispec

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/v2/mcp"

	"goodkind.io/clyde/internal/cli/clipboard"
	"goodkind.io/clyde/internal/cli/output"
	"goodkind.io/clyde/internal/daemon"
	"goodkind.io/clyde/internal/response"
	"goodkind.io/clyde/internal/tokencount"
	"goodkind.io/clyde/internal/util"
)

type resultKind uint8

const (
	resultKindValue resultKind = iota + 1
	resultKindArtifact
)

func (kind resultKind) String() string {
	switch kind {
	case resultKindValue:
		return "value"
	case resultKindArtifact:
		return "artifact"
	default:
		return "unknown"
	}
}

// StructuredPayload is the closed JSON payload contract for clispec outputs.
type StructuredPayload interface {
	isClispecStructuredPayload()
}

// Result is the closed operation result contract.
type Result interface {
	isClispecResult()
	kind() resultKind
}

type valueResult struct {
	Payload StructuredPayload
	Text    string
}

type artifactResult struct {
	Payload      StructuredPayload
	Body         []byte
	DefaultPath  string
	Pipe         bool
	Text         string
	InlineText   string
	Tokens       *tokencount.Spec
	ExactTokens  *tokencount.Estimate
	Requested    []statPair
	Conversation []statPair
	Truncated    bool
	Original     *daemon.ExportSize
}

func (valueResult) isClispecResult()    {}
func (artifactResult) isClispecResult() {}

func (valueResult) kind() resultKind    { return resultKindValue }
func (artifactResult) kind() resultKind { return resultKindArtifact }

func renderCLIResult(
	ctx context.Context,
	out io.Writer,
	errOut io.Writer,
	format output.Format,
	wantKind resultKind,
	result Result,
) error {
	if err := requireResultKind(wantKind, result); err != nil {
		return err
	}

	if err := renderCLIResultBody(ctx, out, format, result); err != nil {
		return err
	}

	if copyRequested(ctx) {
		return copyResultToClipboard(ctx, errOut, format, result)
	}

	return writePipeStats(errOut, result)
}

func writePipeStats(errOut io.Writer, result Result) error {
	typed, ok := result.(artifactResult)
	if !ok || !typed.Pipe || (typed.Tokens == nil && typed.ExactTokens == nil) {
		return nil
	}

	stats := wroteConfirmation("stdout", typed.Body, resultStats(result, typed.Body))
	if _, err := io.WriteString(errOut, stats); err != nil {
		slog.Warn(
			"clispec.result.stdout_stats_failed",
			"concern",
			"cli.output",
			"component",
			"clispec",
			"err",
			err,
		)

		return fmt.Errorf("write stdout stats: %w", err)
	}

	return nil
}

// renderCLIResultBody writes the result to the terminal in the chosen format,
// exactly as it would without --copy. The global --copy flag is layered on top
// by renderCLIResult after this returns, so copy is additive and never replaces
// normal stdout or file output.
func renderCLIResultBody(
	ctx context.Context,
	writer io.Writer,
	format output.Format,
	result Result,
) error {
	switch typed := result.(type) {
	case valueResult:
		if format == output.FormatJSON {
			return writeStructuredJSON(ctx, writer, typed.Payload)
		}

		if err := writeCLITextBody(
			ctx,
			writer,
			typed.Text,
			"clispec.result.write_text_failed",
			"write value result text",
		); err != nil {
			return err
		}

		return nil
	case artifactResult:
		return renderCLIArtifactResult(ctx, writer, format, typed)
	default:
		return fmt.Errorf("clispec: unsupported cli result %T", result)
	}
}

func renderCLIArtifactResult(
	ctx context.Context,
	writer io.Writer,
	format output.Format,
	result artifactResult,
) error {
	if result.Pipe {
		return writeRawBytes(writer, result.Body)
	}

	path := result.DefaultPath
	if path == "" {
		return renderCLIInlineArtifactResult(ctx, writer, format, result)
	}

	if err := writeFile(path, result.Body); err != nil {
		return err
	}

	if format == output.FormatJSON {
		return writeStructuredJSON(ctx, writer, result.Payload)
	}

	if err := writeCLITextBody(
		ctx,
		writer,
		result.Text,
		"clispec.result.write_artifact_text_failed",
		"write artifact result text",
	); err != nil {
		return err
	}

	return nil
}

// clipboardCopy is the seam for the platform clipboard. Tests swap it so they
// never touch the real pasteboard.
var clipboardCopy = clipboard.Copy

// copyResultToClipboard honors the global --copy flag. It is layered on top of
// normal output, so the terminal still writes the result to stdout or a file;
// copy is additive, never a replacement. The copied bytes match the selected
// format, so --format json copies the JSON a reader would see. The size
// confirmation goes to errOut (stderr) so it never corrupts piped stdout data.
// This is the single place copy is applied, so no command implements copy.
func copyResultToClipboard(
	ctx context.Context,
	errOut io.Writer,
	format output.Format,
	result Result,
) error {
	body, err := resultCopyBytes(ctx, format, result)
	if err != nil {
		return err
	}

	if err := clipboardCopy(ctx, body); err != nil {
		slog.WarnContext(
			ctx,
			"clispec.result.copy_failed",
			"concern",
			"cli.output",
			"component",
			"clispec",
			"err",
			err,
		)

		return fmt.Errorf("copy output to clipboard: %w", err)
	}

	if _, err := fmt.Fprint(errOut, copyConfirmation(body, resultStats(result, body))); err != nil {
		slog.WarnContext(
			ctx,
			"clispec.result.copy_confirm_failed",
			"concern",
			"cli.output",
			"component",
			"clispec",
			"err",
			err,
		)

		return fmt.Errorf("write copy confirmation: %w", err)
	}

	return nil
}

// resultCopyBytes returns the bytes to copy for a result in the selected format.
// JSON copies the same structured document the terminal renders; every other
// format copies the raw content body (the artifact body or the value text), not
// the trace-id metadata header.
func resultCopyBytes(ctx context.Context, format output.Format, result Result) ([]byte, error) {
	if format == output.FormatJSON {
		var buf bytes.Buffer
		if err := writeStructuredJSON(ctx, &buf, resultStructuredPayload(result)); err != nil {
			return nil, err
		}

		return buf.Bytes(), nil
	}

	switch typed := result.(type) {
	case artifactResult:
		return typed.Body, nil
	case valueResult:
		return []byte(typed.Text), nil
	default:
		return nil, fmt.Errorf("clispec: unsupported cli result %T for copy", result)
	}
}

// resultStructuredPayload returns the structured payload of a result for JSON
// copying, or nil when the result carries none.
func resultStructuredPayload(result Result) StructuredPayload {
	switch typed := result.(type) {
	case artifactResult:
		return typed.Payload
	case valueResult:
		return typed.Payload
	default:
		return nil
	}
}

type statPair struct {
	label string
	value string
}

type bodyStats struct {
	exact        *tokencount.Estimate
	estimate     tokencount.Estimate
	model        string
	requested    []statPair
	conversation []statPair
	truncated    bool
	original     *daemon.ExportSize
}

func copyConfirmation(body []byte, stats bodyStats) string {
	return "copied to clipboard\n" + statsLines(body, stats)
}

func wroteConfirmation(path string, body []byte, stats bodyStats) string {
	return "wrote: " + path + "\n" + statsLines(body, stats)
}

const (
	statIndent    = "  "
	sectionIndent = "    "
)

type statSection struct {
	title string
	pairs []statPair
}

func statsLines(body []byte, stats bodyStats) string {
	final := daemon.ExportSize{
		Lines:  util.CountLines(body),
		Chars:  utf8.RuneCount(body),
		Bytes:  len(body),
		Tokens: 0,
	}
	tokenizer := ""
	if stats.exact != nil {
		final.Tokens = stats.exact.Tokens
		tokenizer = stats.exact.Tokenizer
	}

	var header []statPair
	if stats.model != "" {
		header = append(header, statPair{label: "model", value: stats.model})
	}

	finalPairs := append(sizePairs(final, tokenizer, ""), estimatePairs(stats.estimate)...)
	truncated := stats.truncated && stats.original != nil
	if len(stats.requested) == 0 && len(stats.conversation) == 0 && !truncated {
		untitled := statSection{title: "", pairs: append(header, finalPairs...)}

		return renderSections([]statSection{untitled})
	}

	sections := []statSection{
		{title: "", pairs: header},
		{title: "requested", pairs: stats.requested},
		{title: "conversation", pairs: stats.conversation},
	}
	if truncated {
		original := *stats.original
		trimmed := daemon.ExportSize{
			Lines:  original.Lines - final.Lines,
			Chars:  original.Chars - final.Chars,
			Bytes:  original.Bytes - final.Bytes,
			Tokens: 0,
		}
		if original.Tokens > 0 && final.Tokens > 0 {
			trimmed.Tokens = original.Tokens - final.Tokens
		}

		sections = append(
			sections,
			statSection{title: "original", pairs: sizePairs(original, tokenizer, "")},
			statSection{title: "trimmed", pairs: sizePairs(trimmed, tokenizer, "-")},
		)
	}

	sections = append(sections, statSection{title: "final", pairs: finalPairs})

	return renderSections(sections)
}

func sizePairs(size daemon.ExportSize, tokenizer string, sign string) []statPair {
	pairs := []statPair{
		{label: "lines", value: sign + util.FormatGroupedInt(size.Lines)},
		{label: "chars", value: sign + util.FormatGroupedInt(size.Chars)},
		{label: "size", value: sign + util.FormatHumanBytes(int64(size.Bytes))},
	}
	if size.Tokens > 0 {
		tokens := tokencount.Estimate{Tokenizer: tokenizer, Tokens: size.Tokens}
		pairs = append(pairs, statPair{label: "tokens", value: sign + formatEstimate(tokens)})
	}

	return pairs
}

func estimatePairs(estimate tokencount.Estimate) []statPair {
	if estimate.Tokenizer == "" {
		return nil
	}

	return []statPair{{label: "estimate", value: formatEstimate(estimate)}}
}

func renderSections(sections []statSection) string {
	var lines strings.Builder

	for _, section := range sections {
		if len(section.pairs) == 0 {
			continue
		}

		indent := statIndent
		if section.title != "" {
			if lines.Len() > 0 {
				lines.WriteString("\n")
			}

			_, _ = fmt.Fprintf(&lines, "%s%s\n", statIndent, section.title)
			indent = sectionIndent
		}

		width := 0

		for _, pair := range section.pairs {
			width = max(width, len(pair.label)+1)
		}

		for _, pair := range section.pairs {
			_, _ = fmt.Fprintf(&lines, "%s%-*s %s\n", indent, width, pair.label+":", pair.value)
		}
	}

	return lines.String()
}

func formatEstimate(estimate tokencount.Estimate) string {
	return fmt.Sprintf("%s (%s)", util.FormatGroupedInt(estimate.Tokens), estimate.Tokenizer)
}

func resultStats(result Result, body []byte) bodyStats {
	stats := bodyStats{
		exact:        nil,
		estimate:     tokencount.Estimate{Tokenizer: "", Tokens: 0},
		model:        "",
		requested:    nil,
		conversation: nil,
		truncated:    false,
		original:     nil,
	}

	typed, ok := result.(artifactResult)
	if !ok {
		return stats
	}

	if typed.Tokens != nil {
		stats.estimate = typed.Tokens.Count(string(body))
		stats.model = typed.Tokens.Model
	}

	stats.conversation = typed.Conversation
	if bytes.Equal(body, typed.Body) {
		stats.exact = typed.ExactTokens
		stats.requested = typed.Requested
		stats.truncated = typed.Truncated
		stats.original = typed.Original
	}

	return stats
}

func renderCLIInlineArtifactResult(
	ctx context.Context,
	writer io.Writer,
	format output.Format,
	result artifactResult,
) error {
	if format == output.FormatJSON {
		return writeStructuredJSON(ctx, writer, result.Payload)
	}

	if err := writeCLITextBody(
		ctx,
		writer,
		result.Text,
		"clispec.result.write_inline_artifact_text_failed",
		"write inline artifact text",
	); err != nil {
		return err
	}

	return nil
}

func renderMCPResult(
	ctx context.Context,
	wantKind resultKind,
	result Result,
) (*mcp.CallToolResult, error) {
	if err := requireResultKind(wantKind, result); err != nil {
		return nil, err
	}

	switch typed := result.(type) {
	case valueResult:
		return newMCPStructuredResult(ctx, typed.Payload, typed.Text)
	case artifactResult:
		if typed.DefaultPath != "" {
			if err := writeFile(typed.DefaultPath, typed.Body); err != nil {
				return nil, err
			}

			// Return only the receipt text and structured payload when the result wrote a file.
			return newMCPStructuredResult(ctx, typed.Payload, typed.Text)
		}

		text := typed.InlineText
		if text == "" {
			text = string(typed.Body)
		}

		return newMCPStructuredResult(ctx, typed.Payload, text)
	default:
		return nil, fmt.Errorf("clispec: unsupported mcp result %T", result)
	}
}

func requireResultKind(wantKind resultKind, result Result) error {
	if result == nil {
		return fmt.Errorf("clispec: nil result for %s output", wantKind)
	}

	if result.kind() != wantKind {
		return fmt.Errorf(
			"clispec: operation declared %s output but returned %s",
			wantKind,
			result.kind(),
		)
	}

	return nil
}

func writeStructuredJSON(ctx context.Context, writer io.Writer, payload StructuredPayload) error {
	body, err := marshalStructuredPayload(payload)
	if err != nil {
		return err
	}

	if err := response.WriteJSON(ctx, writer, body, response.JSONCompact); err != nil {
		slog.WarnContext(
			ctx,
			"clispec.result.write_json_failed",
			"concern",
			"cli.conversation",
			"component",
			"clispec",
			"err",
			err,
		)

		return fmt.Errorf("write structured json: %w", err)
	}

	return nil
}

func marshalStructuredPayload(payload StructuredPayload) ([]byte, error) {
	if payload == nil {
		slog.Warn(
			"clispec.result.payload_missing",
			"concern",
			"cli.conversation",
			"component",
			"clispec",
		)

		return nil, fmt.Errorf("clispec: structured payload is required")
	}

	body, err := json.Marshal(payload)
	if err != nil {
		slog.Warn(
			"clispec.result.payload_marshal_failed",
			"concern",
			"cli.conversation",
			"component",
			"clispec",
			"err",
			err,
		)

		return nil, fmt.Errorf("marshal clispec payload: %w", err)
	}

	return body, nil
}

func newMCPStructuredResult(
	ctx context.Context,
	payload StructuredPayload,
	text string,
) (*mcp.CallToolResult, error) {
	body, err := marshalStructuredPayload(payload)
	if err != nil {
		return nil, err
	}

	encoded, err := response.JSON(ctx, body, response.JSONCompact)
	if err != nil {
		slog.WarnContext(
			ctx,
			"clispec.result.encode_structured_response_failed",
			"concern",
			"mcp.server.context",
			"component",
			"clispec",
			"err",
			err,
		)

		return nil, fmt.Errorf("encode structured response: %w", err)
	}

	return mcp.NewToolResultStructured(json.RawMessage(encoded), text), nil
}

func writeRawBytes(writer io.Writer, body []byte) error {
	if _, err := writer.Write(body); err != nil {
		slog.Warn(
			"clispec.result.raw_write_failed",
			"concern",
			"cli.conversation",
			"component",
			"clispec",
			"err",
			err,
		)

		return fmt.Errorf("clispec: write raw bytes: %w", err)
	}

	return nil
}

func writeCLITextBody(
	ctx context.Context,
	writer io.Writer,
	text string,
	writeFailureEvent string,
	writeFailureOperation string,
) error {
	if _, err := io.WriteString(writer, text); err != nil {
		slog.WarnContext(
			ctx,
			writeFailureEvent,
			"concern",
			"cli.conversation",
			"component",
			"clispec",
			"err",
			err,
		)

		return fmt.Errorf("%s: %w", writeFailureOperation, err)
	}

	return nil
}

func writeFile(path string, body []byte) error {
	slog.Debug(
		"clispec.result.write_file",
		"concern",
		"cli.conversation",
		"component",
		"clispec",
		"path",
		path,
		"bytes",
		len(body),
	)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		slog.Warn(
			"clispec.result.write_file_failed",
			"concern",
			"cli.conversation",
			"component",
			"clispec",
			"path",
			path,
			"err",
			err,
		)

		return fmt.Errorf("clispec: write file %s: %w", path, err)
	}

	if err := os.Chmod(path, 0o600); err != nil {
		slog.Warn(
			"clispec.result.set_file_permissions_failed",
			"concern",
			"cli.conversation",
			"component",
			"clispec",
			"path",
			path,
			"err",
			err,
		)

		return fmt.Errorf("clispec: set file permissions %s: %w", path, err)
	}

	return nil
}
