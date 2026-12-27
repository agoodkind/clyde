// Package exportargs declares the conversation export arguments for every
// surface that accepts them: the terminal command, the MCP tool, and the
// compaction argument reader.
//
// This package imports internal/conversation alone. internal/clispec imports
// internal/daemon, and internal/daemon imports internal/reorientinject, so an
// import of internal/clispec from the compaction path creates an import cycle.
package exportargs

import (
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"

	"github.com/spf13/pflag"

	"goodkind.io/clyde/internal/conversation"
)

const (
	logConcern   = "conversation.export"
	logComponent = "conversation"
)

// Kind is the value shape of one argument.
type Kind uint8

const (
	// KindString is free text.
	KindString Kind = iota
	// KindInt is a whole number.
	KindInt
	// KindBool is an on or off switch.
	KindBool
	// KindEnum is a string constrained to Values.
	KindEnum
	// KindEnumList is a comma-separated list constrained to Values.
	KindEnumList
)

// Declaration is one export argument. It states no storage location, because
// each surface stores a parsed value in its own input struct.
type Declaration struct {
	// Canonical is the snake_case name. The terminal flag dash-spells it, and
	// the MCP property uses it verbatim.
	Canonical   string
	Kind        Kind
	Description string
	// Required rejects a command or a tool call that omits this argument.
	Required    bool
	Values      []string
	DefaultStr  string
	DefaultInt  int
	DefaultBool bool
	// CLIOnly keeps this argument off the MCP surface.
	CLIOnly bool
}

// flagName returns the dash-spelled argument name.
func (d Declaration) flagName() string {
	return strings.ReplaceAll(d.Canonical, "_", "-")
}

func stringDeclaration(canonical, description string) Declaration {
	return Declaration{
		Canonical:   canonical,
		Kind:        KindString,
		Description: description,
		Required:    false,
		Values:      nil,
		DefaultStr:  "",
		DefaultInt:  0,
		DefaultBool: false,
		CLIOnly:     false,
	}
}

func intDeclaration(canonical, description string) Declaration {
	return Declaration{
		Canonical:   canonical,
		Kind:        KindInt,
		Description: description,
		Required:    false,
		Values:      nil,
		DefaultStr:  "",
		DefaultInt:  0,
		DefaultBool: false,
		CLIOnly:     false,
	}
}

func boolDeclaration(canonical, description string, cliOnly bool) Declaration {
	return Declaration{
		Canonical:   canonical,
		Kind:        KindBool,
		Description: description,
		Required:    false,
		Values:      nil,
		DefaultStr:  "",
		DefaultInt:  0,
		DefaultBool: false,
		CLIOnly:     cliOnly,
	}
}

func enumDeclaration(canonical, description, defaultValue string, values []string) Declaration {
	return Declaration{
		Canonical:   canonical,
		Kind:        KindEnum,
		Description: description,
		Required:    false,
		Values:      values,
		DefaultStr:  defaultValue,
		DefaultInt:  0,
		DefaultBool: false,
		CLIOnly:     false,
	}
}

func enumListDeclaration(
	canonical string,
	description string,
	values []string,
	required bool,
) Declaration {
	return Declaration{
		Canonical:   canonical,
		Kind:        KindEnumList,
		Description: description,
		Required:    required,
		Values:      values,
		DefaultStr:  "",
		DefaultInt:  0,
		DefaultBool: false,
		CLIOnly:     false,
	}
}

var whitespaceEnumValues = []string{
	string(conversation.WhitespacePreserve),
	string(conversation.WhitespaceTidy),
	string(conversation.WhitespaceCompact),
	string(conversation.WhitespaceDense),
}

// Compact has no shortcut. internal/clispec/export_flags_test.go asserts that
// the terminal declares no compact flag.
var whitespaceShortcutModes = []conversation.WhitespaceMode{
	conversation.WhitespacePreserve,
	conversation.WhitespaceTidy,
	conversation.WhitespaceDense,
}

var exportFormatValues = []string{
	string(conversation.ExportFormatMarkdown),
	string(conversation.ExportFormatHTML),
	string(conversation.ExportFormatJSON),
	string(conversation.ExportFormatPlainText),
}

var contentShortcutDescriptions = map[string]string{
	"chat":              "Include conversation chat text.",
	"thinking":          "Include assistant thinking blocks.",
	"tool_calls":        "Include tool calls.",
	"tool_outputs":      "Include tool result bodies.",
	"system_prompts":    "Include system-injected prompts.",
	"system_messages":   "Include provider system transcript records.",
	"injected":          "Include hook-pushed context inside user messages.",
	"raw_json_metadata": "Include JSON metadata fields.",
	"tools":             "Include summary-only tool lines.",
	"all":               "Include every non-tool kind plus tool outputs.",
}

// Declarations returns the export arguments in a stable order.
func Declarations() []Declaration {
	declarations := []Declaration{
		enumDeclaration(
			"format",
			"markdown, html, json, or plain_text.",
			string(conversation.ExportFormatMarkdown),
			exportFormatValues,
		),
		enumDeclaration(
			"whitespace",
			"preserve, tidy, compact, or dense.",
			"",
			whitespaceEnumValues,
		),
		intDeclaration("history_start", "First message index to include."),
		stringDeclaration(
			"include_compactions",
			"Compaction segments to export: 0, 0,1, 0..2, or all. Defaults to 0.",
		),
		boolDeclaration(
			"full_history",
			"Export all compaction segments. Equivalent to --include-compactions all.",
			false,
		),
		stringDeclaration(
			"roles",
			"Keep messages from these comma-separated roles, such as user or assistant.",
		),
		intDeclaration(
			"last_n",
			"Keep the last N visible messages that match the selected segments and roles.",
		),
		intDeclaration(
			"max_lines",
			"Keep only the last N rendered lines after whitespace compression. Zero leaves the output uncapped.",
		),
		stringDeclaration(
			"max_tokens",
			"Cap the rendered body to a token budget, keeping the tail. Accepts human sizes like 200000, 200,000, 200k, or 1m. Empty leaves the output uncapped.",
		),
		stringDeclaration(
			"token_model",
			"Override the model whose tokenizer counts --max-tokens (for example gpt-4o). Empty derives it from the conversation's provider and model.",
		),
		enumListDeclaration(
			"only",
			"Content kinds to export, comma-separated: chat, thinking, tools, tool_calls, tool_outputs, system_prompts, system_messages, injected, raw_json_metadata, plus all.",
			conversation.ContentKindSelectorValues(),
			true,
		),
	}

	selectors := conversation.ContentKindSelectorValues()
	declarations = slices.Grow(declarations, len(whitespaceShortcutModes)+len(selectors))

	for _, mode := range whitespaceShortcutModes {
		declarations = append(
			declarations,
			boolDeclaration(string(mode), "Use "+string(mode)+" whitespace.", true),
		)
	}

	for _, selector := range selectors {
		declarations = append(
			declarations,
			boolDeclaration(selector, contentShortcutDescription(selector), true),
		)
	}

	return declarations
}

func contentShortcutDescription(selector string) string {
	if described, ok := contentShortcutDescriptions[selector]; ok {
		return described
	}

	return "Include " + selector + " content."
}

// values stores one parse result before it becomes export options. Each map is
// keyed by the declaration's canonical name and stores the pointer pflag writes
// through.
type values struct {
	strings map[string]*string
	ints    map[string]*int
	bools   map[string]*bool
	lists   map[string]*[]string
}

func newValues() values {
	return values{
		strings: map[string]*string{},
		ints:    map[string]*int{},
		bools:   map[string]*bool{},
		lists:   map[string]*[]string{},
	}
}

func (v values) stringValue(canonical string) string {
	if stored, ok := v.strings[canonical]; ok && stored != nil {
		return *stored
	}

	return ""
}

func (v values) intValue(canonical string) int {
	if stored, ok := v.ints[canonical]; ok && stored != nil {
		return *stored
	}

	return 0
}

func (v values) boolValue(canonical string) bool {
	if stored, ok := v.bools[canonical]; ok && stored != nil {
		return *stored
	}

	return false
}

func (v values) listValue(canonical string) []string {
	if stored, ok := v.lists[canonical]; ok && stored != nil {
		return *stored
	}

	return nil
}

// Parse reads command-line style arguments into export options. An undeclared
// or malformed argument returns an error and no options.
func Parse(args []string) (conversation.ExportOptions, error) {
	set := pflag.NewFlagSet("export", pflag.ContinueOnError)
	// The parser has no terminal, so pflag's usage output goes nowhere. The
	// returned error carries the reason.
	set.SetOutput(io.Discard)
	stored := newValues()

	for _, declaration := range Declarations() {
		register(set, declaration, stored)
	}

	if err := set.Parse(args); err != nil {
		slog.Warn(
			"conversation.exportargs.parse_failed",
			"concern",
			logConcern,
			"component",
			logComponent,
			"err",
			err,
		)

		return conversation.ExportOptions{}, fmt.Errorf("parse export arguments: %w", err)
	}

	return resolve(stored)
}

func register(set *pflag.FlagSet, declaration Declaration, stored values) {
	name := declaration.flagName()
	switch declaration.Kind {
	case KindString, KindEnum:
		stored.strings[declaration.Canonical] = set.String(
			name,
			declaration.DefaultStr,
			declaration.Description,
		)
	case KindInt:
		stored.ints[declaration.Canonical] = set.Int(
			name,
			declaration.DefaultInt,
			declaration.Description,
		)
	case KindBool:
		stored.bools[declaration.Canonical] = set.Bool(
			name,
			declaration.DefaultBool,
			declaration.Description,
		)
	case KindEnumList:
		stored.lists[declaration.Canonical] = set.StringSlice(name, nil, declaration.Description)
	}
}

func resolve(stored values) (conversation.ExportOptions, error) {
	options := conversation.ExportOptions{
		Format:       conversation.ExportFormat(stored.stringValue("format")),
		HistoryStart: stored.intValue("history_start"),
		Roles:        conversation.SplitRoles(stored.stringValue("roles")),
		LastN:        stored.intValue("last_n"),
		MaxLines:     stored.intValue("max_lines"),
		MaxTokens:    stored.stringValue("max_tokens"),
		TokenModel:   stored.stringValue("token_model"),
		Whitespace:   resolveWhitespace(stored),
		Content:      conversation.NewContentKindSet(),
		Compaction: conversation.CompactionExportOptions{
			IncludeSelector: stored.stringValue("include_compactions"),
			FullHistory:     stored.boolValue("full_history"),
		},
	}
	// Content stays the empty set when the arguments pick no content kind. The
	// compaction split keeps every kind for an empty set. ResolveContentKinds
	// rejects an empty pick; the terminal and MCP export commands run that
	// check themselves.
	if selectors := selectedContentKinds(stored); len(selectors) > 0 {
		content, err := conversation.ResolveContentKinds(selectors)
		if err != nil {
			slog.Warn(
				"conversation.exportargs.content_invalid",
				"concern",
				logConcern,
				"component",
				logComponent,
				"err",
				err,
			)

			return conversation.ExportOptions{}, fmt.Errorf("select content kinds: %w", err)
		}

		options.Content = content
	}

	compaction, err := conversation.NormalizeCompactionExportOptions(
		options.Compaction,
		options.HistoryStart,
		options.LastN,
	)
	if err != nil {
		slog.Warn(
			"conversation.exportargs.compaction_invalid",
			"concern",
			logConcern,
			"component",
			logComponent,
			"err",
			err,
		)

		return conversation.ExportOptions{}, fmt.Errorf("select compaction controls: %w", err)
	}

	options.Compaction = compaction

	return options, nil
}

// resolveWhitespace returns the whitespace mode the arguments named. A shortcut
// wins over the enum, the last shortcut wins over an earlier one, and arguments
// that name no mode leave the rendered output untouched.
func resolveWhitespace(stored values) conversation.WhitespaceMode {
	mode := conversation.WhitespaceMode(stored.stringValue("whitespace"))

	for _, shortcut := range whitespaceShortcutModes {
		if stored.boolValue(string(shortcut)) {
			mode = shortcut
		}
	}

	if mode == "" {
		return conversation.WhitespacePreserve
	}

	return mode
}

// selectedContentKinds returns the selector values from the only list and from
// the per-kind shortcuts. It returns nil when the arguments select no kind.
func selectedContentKinds(stored values) []string {
	selectors := append([]string(nil), stored.listValue("only")...)

	for _, selector := range conversation.ContentKindSelectorValues() {
		if stored.boolValue(selector) {
			selectors = append(selectors, selector)
		}
	}

	return selectors
}
