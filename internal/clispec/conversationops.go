package clispec

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/v2/mcp"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"goodkind.io/clyde/internal/cli"
	"goodkind.io/clyde/internal/clock"
	conv "goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/daemon"
	"goodkind.io/clyde/internal/homedir"
	"goodkind.io/clyde/internal/providerid"
)

// searchInput is the raw input of the single conversation operation. The
// optional conversation id positional selects one conversation; the remaining
// flags decide whether the operation searches, reads, windows, or browses.
type searchInput struct {
	Query           string
	Backend         string
	ConversationID  string
	Provider        string
	WorkspaceRoot   string
	Roles           string
	After           string
	Until           string
	Limit           int
	Offset          int
	Around          int
	Window          int
	LoadRules       string
	Cursor          string
	MinScore        float64
	IncludeArchived bool
}

func (searchInput) isClispecInput() {}

type conversationInfoInput struct {
	ConversationID string
}

func (conversationInfoInput) isClispecInput() {}

// searchMode is the closed set of behaviors the single search operation
// dispatches to, chosen in Prepare from which inputs are set.
type searchMode uint8

const (
	// searchModeDiscover runs a corpus or conversation-scoped search and prints
	// the fat result. Query is set.
	searchModeDiscover searchMode = iota
	// searchModeReadWindow reads a context window around a message index. Query
	// is empty, conversation and a non-negative around are set.
	searchModeReadWindow
	// searchModeReadConversation prints a whole conversation transcript. Query
	// is empty, conversation is set, around is negative.
	searchModeReadConversation
	// searchModeBrowse lists conversation metadata. Query and conversation are
	// both empty.
	searchModeBrowse
)

// searchPayload is the resolved, validated input the single operation's Run
// consumes. Prepare parses provider, workspace, roles, and time bounds once and
// records the mode so Run only dispatches.
type searchPayload struct {
	Mode         searchMode
	SearchOpts   conv.SearchConversationsOptions
	ListOpts     conv.ListOptions
	Conversation string
	Around       int
	Window       int
	// LoadRules is the loading-rules tag passed back from a search hit for a
	// window read, so the context counts over the sequence the hit's index
	// refers to.
	LoadRules string
}

func (searchPayload) isClispecPrepared() {}

type conversationInfoPayload struct {
	ConversationID string
}

func (conversationInfoPayload) isClispecPrepared() {}

// ConversationProviderList returns the registered conversation providers as a
// display-ready English list.
func ConversationProviderList() string {
	return formatConversationProviderList(true)
}

func formatConversationProviderList(titleCase bool) string {
	providers := daemon.ConversationProviders()

	labels := make([]string, 0, len(providers))
	for _, provider := range providers {
		label := provider.String()
		if titleCase && label != "" {
			label = strings.ToUpper(label[:1]) + label[1:]
		}

		labels = append(labels, label)
	}

	return formatEnglishList(labels)
}

func formatEnglishList(values []string) string {
	switch len(values) {
	case 0:
		return ""
	case 1:
		return values[0]
	case 2:
		return values[0] + " and " + values[1]
	default:
		return strings.Join(values[:len(values)-1], ", ") + ", and " + values[len(values)-1]
	}
}

// ConversationGroup returns the terminal parent for conversation operations.
func ConversationGroup() *Group {
	return conversationGroup
}

// conversationGroup is the terminal parent for conversation operations.
var conversationGroup = &Group{
	Use:     cli.ConversationGroupName,
	Short:   "Inspect " + ConversationProviderList() + " conversations",
	Long:    "Inspect indexed " + ConversationProviderList() + " conversations: search across or within conversations, read a transcript or a context window, browse metadata, inspect static conversation info, rebuild recovery context, and export transcripts. Clyde reads provider-owned artifacts and never mutates them.",
	Example: cli.ConversationBrowseCommand() + " --query \"auth timeout\"\n" + cli.ConversationBrowseCommand() + " zed:1a2b3c --around 42\nclyde conversation export zed:1a2b3c --only chat --stdout",
	Parent:  nil,
}

func conversationInfoOp() Operation[conversationInfoInput, conversationInfoPayload] {
	return Operation[conversationInfoInput, conversationInfoPayload]{
		Name:       Name{Canonical: "conversation_info", CLIOverride: "info"},
		Group:      conversationGroup,
		Surfaces:   SurfaceSet{CLI: true, MCP: true},
		outputKind: resultKindValue,
		Short:      "Show static information about a conversation.",
		Long:       "Print one conversation's record metadata, message and tool counts, compaction count, and compaction segment stack.",
		Examples:   []string{"clyde conversation info claude:1a2b3c"},
		Args: []Arg[conversationInfoInput]{
			PositionalArg(
				"conversation_id",
				"Conversation id, native id, title, or artifact path.",
				func(in *conversationInfoInput, v string) { in.ConversationID = v },
			),
		},
		Params: nil,
		New: func() conversationInfoInput {
			return conversationInfoInput{
				ConversationID: "",
			}
		},
		MCPTaskSupport: "",
		MCPTaskRun:     nil,
		mcpTaskResult:  nil,
		Children:       nil,
		Prepare: func(in conversationInfoInput) (conversationInfoPayload, error) {
			return conversationInfoPayload(in), nil
		},
		Run: nil,
		runResult: func(ctx context.Context, p conversationInfoPayload) (Result, error) {
			info, err := daemon.GetConversationInfo(ctx, p.ConversationID)
			if err != nil {
				return nil, conversationLookupError(
					p.ConversationID,
					logFail(
						ctx,
						surfaceFromContext(ctx),
						"info_failed",
						"get conversation info",
						err,
					),
				)
			}

			text := formatConversationInfo(info)

			return valueResult{
				Payload: conversationInfoOutputFromDomain(info),
				Text:    text,
			}, nil
		},
	}
}

// searchOp is the single conversation read-and-search operation. It renders to
// the terminal command `clyde conversation search` and the MCP tool
// `clyde_search`. Every input is an optional flag, and Run dispatches on the
// prepared mode: query alone searches the corpus, query plus conversation scopes
// the search to one conversation, conversation alone reads it (a context window
// when around is set, otherwise the whole transcript), and neither browses
// metadata.
func searchParams() []Param[searchInput] {
	return []Param[searchInput]{
		StringParam(
			"query",
			"Text or semantic query to find in transcript messages.",
			"",
			false,
			func(in *searchInput, v string) { in.Query = v },
		),
		StringParam(
			"backend",
			"Search backend: milvus or local. Omit to use the configured search policy.",
			"",
			false,
			func(in *searchInput, v string) { in.Backend = v },
		),
		StringParam(
			"provider",
			"Provider filter: "+formatConversationProviderList(false)+".",
			"",
			false,
			func(in *searchInput, v string) { in.Provider = v },
		),
		StringParam(
			"workspace",
			"Workspace root filter.",
			"",
			false,
			func(in *searchInput, v string) { in.WorkspaceRoot = v },
		),
		StringParam(
			"roles",
			"Comma-separated message roles to keep, such as user or assistant.",
			"",
			false,
			func(in *searchInput, v string) { in.Roles = v },
		),
		StringParam(
			"after",
			"Keep messages at or after this time (RFC3339 or YYYY-MM-DD).",
			"",
			false,
			func(in *searchInput, v string) { in.After = v },
		),
		StringParam(
			"before",
			"Keep messages before this time (RFC3339 or YYYY-MM-DD).",
			"",
			false,
			func(in *searchInput, v string) { in.Until = v },
		),
		IntParam(
			"limit",
			"Maximum matches or conversations to return.",
			conv.DefaultSearchLimit,
			func(in *searchInput, v int) { in.Limit = v },
		),
		IntParam(
			"offset",
			"Result offset for the next page.",
			0,
			func(in *searchInput, v int) { in.Offset = v },
		),
		IntParam(
			"around",
			"Message index to center a read window on.",
			-1,
			func(in *searchInput, v int) { in.Around = v },
		),
		IntParam(
			"window",
			"Messages before and after for a context window.",
			5,
			func(in *searchInput, v int) { in.Window = v },
		),
		StringParam(
			"load_rules",
			"Loading-rules tag from the search hit being read around, so the window counts over the same message sequence its message index refers to. Leave empty for hits without one.",
			"",
			false,
			func(in *searchInput, v string) { in.LoadRules = v },
		),
		StringParam(
			"cursor",
			"Continuation cursor from a previous search result's next_cursor, with the same query and filters. Requires query. The current search source returns no next_cursor and refuses a cursor; page with offset.",
			"",
			false,
			func(in *searchInput, v string) { in.Cursor = v },
		),
		FloatParam(
			"min_score",
			"Drop hits scoring below this relevance floor.",
			0,
			func(in *searchInput, v float64) { in.MinScore = v },
		),
		BoolParam(
			"include_archived",
			"Include archived conversations.",
			false,
			func(in *searchInput, v bool) { in.IncludeArchived = v },
		),
	}
}

func newSearchInput() searchInput {
	return searchInput{
		Query:           "",
		Backend:         "",
		ConversationID:  "",
		Provider:        "",
		WorkspaceRoot:   "",
		Roles:           "",
		After:           "",
		Until:           "",
		Limit:           conv.DefaultSearchLimit,
		Offset:          0,
		Around:          -1,
		Window:          5,
		LoadRules:       "",
		Cursor:          "",
		MinScore:        0,
		IncludeArchived: false,
	}
}

func searchOp() Operation[searchInput, searchPayload] {
	browseCommand := cli.ConversationBrowseCommand()

	return Operation[searchInput, searchPayload]{
		Name:       Name{Canonical: "search", CLIOverride: cli.ConversationSearchName},
		Group:      conversationGroup,
		Surfaces:   SurfaceSet{CLI: true, MCP: true},
		outputKind: resultKindValue,
		Short:      "Search, read, or browse " + ConversationProviderList() + " conversations through the daemon.",
		Long:       "One daemon-backed operation over indexed " + ConversationProviderList() + " conversations. Set --query to search the corpus, or pass CONVERSATION_ID plus --query to search within one conversation. Pass CONVERSATION_ID without --query to read a whole transcript, or add --around to read a context window. Set neither --query nor CONVERSATION_ID to browse conversation metadata.",
		Examples: []string{
			browseCommand + " --query \"auth timeout\" --limit 10",
			browseCommand + " --query \"auth timeout\" --after 2026-05-01 --before 2026-05-21",
			browseCommand + " claude:1a2b3c --query \"auth timeout\"",
			browseCommand + " claude:1a2b3c --around 42 --window 5",
			browseCommand + " --provider zed --limit 20",
		},
		Args: []Arg[searchInput]{
			OptionalPositionalArg(
				"conversation_id",
				"Conversation id, native id, title, or artifact path to scope or read.",
				func(in *searchInput, v string) { in.ConversationID = v },
			),
		},
		Params:         searchParams(),
		New:            newSearchInput,
		MCPTaskSupport: "",
		MCPTaskRun:     nil,
		mcpTaskResult:  nil,
		Children:       nil,
		Prepare:        prepareSearch,
		Run:            nil,
		runResult:      runSearchResult,
	}
}

type searchCommand struct {
	Operation[searchInput, searchPayload]
}

func (op searchCommand) cobraCommand(f *cli.Factory) *cobra.Command {
	cmd := op.Operation.cobraCommand(f)
	prepare := cmd.PreRunE
	run := cmd.RunE
	cmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		if searchCommandHasNoInput(cmd, args) {
			return nil
		}

		return prepare(cmd, args)
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if searchCommandHasNoInput(cmd, args) {
			return cmd.Help()
		}

		return run(cmd, args)
	}

	return cmd
}

func searchCommandHasNoInput(cmd *cobra.Command, args []string) bool {
	return len(args) == 0 && cmd.Flags().NFlag() == 0
}

func searchBackendDescription(backends []conv.SearchBackend) string {
	if len(backends) == 0 {
		return "Search backend. No indexed search backend is currently enabled on the daemon; omit this parameter."
	}

	names := make([]string, 0, len(backends))
	for _, backend := range backends {
		names = append(names, string(backend))
	}

	return "Search backend: " + strings.Join(
		names,
		" or ",
	) + ". Omit to use the configured search policy."
}

func searchBackendMCPOption(backends []conv.SearchBackend) mcp.ToolOption {
	properties := []mcp.PropertyOption{
		mcp.Description(searchBackendDescription(backends)),
	}
	if len(backends) > 0 {
		values := make([]string, 0, len(backends))
		for _, backend := range backends {
			values = append(values, string(backend))
		}

		properties = append(properties, mcp.Enum(values...))
	}

	return mcp.WithString("backend", properties...)
}

func searchToolForBackends(backends []conv.SearchBackend) mcp.Tool {
	searchOperation := searchOp()
	options := []mcp.ToolOption{mcp.WithDescription(searchOperation.mcpDescription())}

	for _, arg := range searchOperation.Args {
		properties := []mcp.PropertyOption{mcp.Description(arg.Description)}
		if arg.Required {
			properties = append(properties, mcp.Required())
		}

		options = append(options, mcp.WithString(arg.MCPName, properties...))
	}

	for _, param := range searchOperation.Params {
		if param.CLIOnly {
			continue
		}

		if param.Canonical == "backend" {
			options = append(options, searchBackendMCPOption(backends))

			continue
		}

		options = append(options, param.mcpOption())
	}

	if searchOperation.MCPTaskSupport != "" {
		options = append(options, mcp.WithTaskSupport(searchOperation.MCPTaskSupport))
	}

	return mcp.NewTool(searchOperation.Name.MCP(), options...)
}

func searchBackendListTransform(
	lookup func(context.Context) ([]conv.SearchBackend, error),
) func(context.Context, []mcp.Tool) []mcp.Tool {
	return func(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
		if lookup == nil || len(tools) <= 1 {
			return tools
		}

		backends, err := lookup(ctx)
		if err != nil {
			slog.DebugContext(
				ctx,
				"mcp.tools_list.search_backends_unavailable",
				"concern",
				"mcp.server.requests",
				"component",
				"clispec",
				"err",
				err,
			)

			return tools
		}

		searchToolName := searchOp().Name.MCP()
		updated := make([]mcp.Tool, len(tools))
		copy(updated, tools)

		for i, tool := range updated {
			if tool.Name == searchToolName {
				updated[i] = searchToolForBackends(backends)

				break
			}
		}

		return updated
	}
}

// prepareSearch parses and validates the raw input into the single payload,
// choosing the behavior from which inputs are set. It rejects an around read
// without a conversation to center on.
func prepareSearch(in searchInput) (searchPayload, error) {
	query := strings.TrimSpace(in.Query)
	conversation := strings.TrimSpace(in.ConversationID)
	if err := conv.SearchBackend(in.Backend).Validate(); err != nil {
		slog.Warn(
			"clispec.search.invalid_backend",
			"concern",
			"cli.conversation",
			"component",
			"clispec",
			"err",
			err,
		)

		return searchPayload{}, fmt.Errorf("prepare search: %w", err)
	}

	if in.Backend != "" && query == "" {
		return searchPayload{}, fmt.Errorf("backend requires a query")
	}

	if in.Around >= 0 && conversation == "" {
		return searchPayload{}, fmt.Errorf("around requires a conversation to center on")
	}

	if strings.TrimSpace(in.Cursor) != "" && query == "" {
		return searchPayload{}, fmt.Errorf("cursor requires a query to continue")
	}

	switch {
	case query != "":
		opts, err := searchConversationsOptionsFromInput(in)
		if err != nil {
			return searchPayload{}, err
		}

		mode := searchModeDiscover

		return searchPayload{
			Mode:       mode,
			SearchOpts: opts,
			ListOpts: conv.ListOptions{
				Limit:           0,
				Offset:          0,
				Provider:        providerid.ProviderUnspecified,
				WorkspaceRoot:   "",
				Query:           "",
				IncludeArchived: false,
				All:             false,
			},
			Conversation: conversation,
			Around:       in.Around,
			Window:       in.Window,
			LoadRules:    strings.TrimSpace(in.LoadRules),
		}, nil
	case conversation != "":
		mode := searchModeReadConversation
		if in.Around >= 0 {
			mode = searchModeReadWindow
		}

		return searchPayload{
			Mode: mode,
			SearchOpts: conv.SearchConversationsOptions{
				Query:                "",
				Backend:              "",
				Limit:                0,
				Offset:               0,
				Provider:             providerid.ProviderUnspecified,
				WorkspaceRoot:        "",
				IncludeArchived:      false,
				Roles:                nil,
				FromUnix:             nil,
				UntilUnix:            nil,
				MinScore:             0,
				PerConversationLimit: 0,
				ConversationID:       "",
				ContextWindow:        0,
				Cursor:               "",
			},
			ListOpts: conv.ListOptions{
				Limit:           0,
				Offset:          0,
				Provider:        providerid.ProviderUnspecified,
				WorkspaceRoot:   "",
				Query:           "",
				IncludeArchived: false,
				All:             false,
			},
			Conversation: conversation,
			Around:       in.Around,
			Window:       in.Window,
			LoadRules:    strings.TrimSpace(in.LoadRules),
		}, nil
	default:
		opts, err := listOptionsFromInput(in)
		if err != nil {
			return searchPayload{}, err
		}

		return searchPayload{
			Mode: searchModeBrowse,
			SearchOpts: conv.SearchConversationsOptions{
				Query:                "",
				Backend:              "",
				Limit:                0,
				Offset:               0,
				Provider:             providerid.ProviderUnspecified,
				WorkspaceRoot:        "",
				IncludeArchived:      false,
				Roles:                nil,
				FromUnix:             nil,
				UntilUnix:            nil,
				MinScore:             0,
				PerConversationLimit: 0,
				ConversationID:       "",
				ContextWindow:        0,
				Cursor:               "",
			},
			ListOpts:     opts,
			Conversation: "",
			Around:       in.Around,
			Window:       in.Window,
			LoadRules:    strings.TrimSpace(in.LoadRules),
		}, nil
	}
}

func runSearchResult(ctx context.Context, p searchPayload) (Result, error) {
	switch p.Mode {
	case searchModeDiscover:
		result, err := daemon.SearchConversations(ctx, p.SearchOpts)
		if err != nil {
			return nil, logOperationError(ctx, "search conversations", err)
		}

		return valueResult{
			Payload: searchConversationsOutputFromDomain(result),
			Text:    formatSearchConversationsResult(result, p.SearchOpts.Query),
		}, nil
	case searchModeReadWindow:
		text, err := daemon.GetConversationContext(
			ctx,
			p.Conversation,
			"",
			p.Around,
			p.Window,
			p.Window,
			p.LoadRules,
		)
		if err != nil {
			return nil, logOperationError(ctx, "get conversation context", err)
		}

		return valueResult{
			Payload: getContextOutput{
				ConversationID: p.Conversation,
				Timestamp:      "",
				MessageIndex:   p.Around,
				Before:         p.Window,
				After:          p.Window,
				Text:           text,
			},
			Text: text,
		}, nil
	case searchModeReadConversation:
		text, err := daemon.GetConversation(ctx, p.Conversation, 0)
		if err != nil {
			return nil, logOperationError(ctx, "get conversation", err)
		}

		return valueResult{
			Payload: getConversationOutput{
				ConversationID: p.Conversation,
				LastN:          0,
				Text:           text,
			},
			Text: text,
		}, nil
	case searchModeBrowse:
		result, err := daemon.ListConversations(ctx, p.ListOpts)
		if err != nil {
			return nil, logOperationError(ctx, "list conversations", err)
		}

		return valueResult{
			Payload: listConversationsOutputFromDomain(result),
			Text:    formatListResult(result),
		}, nil
	default:
		return nil, fmt.Errorf("unknown search mode %d", p.Mode)
	}
}

func listOptionsFromInput(in searchInput) (conv.ListOptions, error) {
	provider, err := providerFilter(in.Provider)
	if err != nil {
		return conv.ListOptions{}, err
	}

	return conv.ListOptions{
		Limit:           in.Limit,
		Offset:          in.Offset,
		Provider:        provider,
		WorkspaceRoot:   cleanWorkspaceRoot(in.WorkspaceRoot),
		Query:           "",
		IncludeArchived: in.IncludeArchived,
		All:             false,
	}, nil
}

func searchConversationsOptionsFromInput(in searchInput) (conv.SearchConversationsOptions, error) {
	provider, err := providerFilter(in.Provider)
	if err != nil {
		return conv.SearchConversationsOptions{}, err
	}

	fromUnix, err := timeBoundUnix(in.After, "after")
	if err != nil {
		return conv.SearchConversationsOptions{}, err
	}

	untilUnix, err := timeBoundUnix(in.Until, "before")
	if err != nil {
		return conv.SearchConversationsOptions{}, err
	}

	return conv.SearchConversationsOptions{
		Query:                in.Query,
		Backend:              conv.SearchBackend(in.Backend),
		Limit:                in.Limit,
		Offset:               in.Offset,
		Provider:             provider,
		WorkspaceRoot:        cleanWorkspaceRoot(in.WorkspaceRoot),
		IncludeArchived:      in.IncludeArchived,
		Roles:                splitRoles(in.Roles),
		FromUnix:             fromUnix,
		UntilUnix:            untilUnix,
		MinScore:             in.MinScore,
		PerConversationLimit: 0,
		ConversationID:       strings.TrimSpace(in.ConversationID),
		ContextWindow:        in.Window,
		Cursor:               strings.TrimSpace(in.Cursor),
	}, nil
}

// splitRoles parses the comma-separated roles flag into the role set, dropping
// empty entries.
func splitRoles(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}

	parts := strings.Split(raw, ",")

	roles := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			roles = append(roles, trimmed)
		}
	}

	return roles
}

// timeBoundLayouts are the accepted spellings for the after and until flags.
var timeBoundLayouts = []string{time.RFC3339, "2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02"}

// timeBoundUnix parses one time flag to a unix timestamp. Empty means
// unbounded and returns zero. Naive spellings (no zone) are interpreted in the
// host's current zone, since the flag describes the operator's wall clock.
func timeBoundUnix(raw string, flagName string) (*int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	hostZone := clock.Now().Location()

	for _, layout := range timeBoundLayouts {
		if parsed, err := time.ParseInLocation(layout, trimmed, hostZone); err == nil {
			bound := parsed.Unix()
			return &bound, nil
		}
	}

	return nil, fmt.Errorf(
		"parse %s %q: want RFC3339, YYYY-MM-DD HH:MM, or YYYY-MM-DD",
		flagName,
		trimmed,
	)
}

func providerFilter(raw string) (conv.Provider, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return providerid.ProviderUnspecified, nil
	}

	provider, ok := providerid.Parse(raw)
	if !ok || !provider.Valid() {
		return providerid.ProviderUnspecified, fmt.Errorf("unsupported provider %q", raw)
	}

	return provider, nil
}

func cleanWorkspaceRoot(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	expanded := homedir.Expand(raw)
	absolute, err := filepath.Abs(expanded)
	if err == nil {
		expanded = absolute
	}

	return filepath.Clean(expanded)
}

func formatListResult(result conv.ListResult) string {
	var out strings.Builder
	fmt.Fprintf(&out, "total_matched: %d\n", result.TotalMatched)
	fmt.Fprintf(&out, "returned_count: %d\n", result.ReturnedCount)
	fmt.Fprintf(&out, "offset: %d\n", result.Offset)
	fmt.Fprintf(&out, "limit: %d\n", result.Limit)
	fmt.Fprintf(&out, "next_offset: %d\n", result.NextOffset)
	fmt.Fprintf(&out, "has_more: %t\n", result.HasMore)
	if len(result.Records) == 0 {
		out.WriteString("\nNo conversations found.\n")
		return out.String()
	}

	out.WriteString("\n")
	writeConversationRecordHeader(&out)

	for _, record := range result.Records {
		writeConversationRecordRow(&out, record)
	}

	return out.String()
}

func formatSearchConversationsResult(result conv.SearchConversationsResult, query string) string {
	var out strings.Builder
	if len(result.Matches) == 0 {
		fmt.Fprintf(&out, "No conversation results found for query: %q\n", query)

		return out.String()
	}

	resultLabel := "results"
	if len(result.Matches) == 1 {
		resultLabel = "result"
	}

	fmt.Fprintf(
		&out,
		"Found %d conversation %s for query: %q\n\n",
		len(result.Matches),
		resultLabel,
		query,
	)

	if result.Source == conv.SearchSourceMixed {
		fmt.Fprintf(&out, "Source: %s\n\n", result.Source)
	}

	for index, match := range result.Matches {
		role := match.Role
		if role == "" {
			role = "unknown"
		}

		fmt.Fprintf(&out, "%d. Conversation message\n", index+1)
		fmt.Fprintf(&out, "   Conversation: %s\n", match.Record.ID)
		fmt.Fprintf(&out, "   Message index: %d\n", match.MessageIndex)
		fmt.Fprintf(&out, "   Role: %s\n", role)
		fmt.Fprintf(&out, "   Timestamp: %s\n", matchTimestampText(match.Timestamp))
		fmt.Fprintf(&out, "   Rank: %d\n", index+1)
		if match.Backend != "" {
			fmt.Fprintf(&out, "   Backend: %s\n", match.Backend)
		}

		snippet := strings.TrimSpace(match.Snippet)

		fence := "```"
		for strings.Contains(snippet, fence) {
			fence += "`"
		}

		fmt.Fprintf(&out, "   Content:\n%s\n", fence)
		out.WriteString(snippet)
		fmt.Fprintf(&out, "\n%s\n", fence)
		if index < len(result.Matches)-1 {
			out.WriteString("\n")
		}
	}

	if result.HasMore {
		if result.NextCursor != "" {
			fmt.Fprintf(&out, "\nMore: --cursor %s\n", result.NextCursor)
		} else {
			fmt.Fprintf(&out, "\nMore: --offset %d\n", result.NextOffset)
		}
	}

	return out.String()
}

func formatConversationInfo(info conv.Info) string {
	var out strings.Builder
	record := info.Record
	stats := info.Stats
	fmt.Fprintf(&out, "conversation_id: %s\n", record.ID)
	fmt.Fprintf(&out, "provider: %s\n", record.Provider.String())
	fmt.Fprintf(&out, "native_id: %s\n", record.NativeID)
	fmt.Fprintf(&out, "title: %s\n", record.Title)
	fmt.Fprintf(&out, "workspace_root: %s\n", record.WorkspaceRoot)
	fmt.Fprintf(&out, "artifact_path: %s\n", record.ArtifactPath)
	fmt.Fprintf(&out, "artifact_kind: %s\n", record.ArtifactKind)
	fmt.Fprintf(&out, "model: %s\n", record.Model)
	fmt.Fprintf(&out, "created_at: %s\n", formatTime(record.CreatedAt))
	fmt.Fprintf(&out, "updated_at: %s\n", formatTime(record.UpdatedAt))
	fmt.Fprintf(&out, "size_bytes: %d\n", record.SizeBytes)
	fmt.Fprintf(&out, "archived: %t\n", record.Archived)
	fmt.Fprintf(&out, "total_messages: %d\n", stats.TotalMessages)
	fmt.Fprintf(&out, "visible_messages: %d\n", stats.VisibleMessages)
	fmt.Fprintf(&out, "user_messages: %d\n", stats.UserMessages)
	fmt.Fprintf(&out, "assistant_messages: %d\n", stats.AssistantMessages)
	fmt.Fprintf(&out, "system_messages: %d\n", stats.SystemMessages)
	fmt.Fprintf(&out, "tool_calls: %d\n", stats.ToolCallCount)
	fmt.Fprintf(&out, "tool_outputs: %d\n", stats.ToolOutputCount)
	fmt.Fprintf(&out, "compactions: %d\n", info.CompactionCount)
	if len(info.Segments) == 0 {
		out.WriteString("\nNo compaction segments found.\n")
		return out.String()
	}

	out.WriteString("\n")
	out.WriteString(
		"segment\thas_summary\tstart_message_index\tend_message_index\tsummary_message_index\tsummary_timestamp\tvisible_messages\ttool_calls\texport_selector\n",
	)

	for _, segment := range info.Segments {
		summaryIndex := ""
		summaryTimestamp := ""
		if segment.HasStartingSummary {
			summaryIndex = strconv.Itoa(segment.SummaryMessageIndex)
			summaryTimestamp = formatTime(segment.SummaryTimestamp)
		}

		fmt.Fprintf(
			&out,
			"%d\t%t\t%d\t%d\t%s\t%s\t%d\t%d\t%d\n",
			segment.Index,
			segment.HasStartingSummary,
			segment.StartMessageIndex,
			segment.EndMessageIndex,
			summaryIndex,
			summaryTimestamp,
			segment.VisibleMessageCount,
			segment.ToolCallCount,
			segment.Index,
		)
	}

	return out.String()
}

func writeConversationRecordHeader(out *strings.Builder) {
	out.WriteString(
		"conversation_id\tprovider\tnative_id\ttitle\tworkspace_root\tartifact_path\tartifact_kind\tmodel\tcreated_at\tupdated_at\tsize_bytes\tarchived\n",
	)
}

func writeConversationRecordRow(out *strings.Builder, record conv.Record) {
	fmt.Fprintf(
		out,
		"%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%t\n",
		tsvField(record.ID),
		tsvField(record.Provider.String()),
		tsvField(record.NativeID),
		tsvField(record.Title),
		tsvField(shortPath(record.WorkspaceRoot)),
		tsvField(record.ArtifactPath),
		tsvField(record.ArtifactKind),
		tsvField(record.Model),
		formatTime(record.CreatedAt),
		formatTime(record.UpdatedAt),
		record.SizeBytes,
		record.Archived,
	)
}

func tsvField(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}

	return value.UTC().Format(time.RFC3339)
}

type conversationNotFoundError string

func (message conversationNotFoundError) Error() string {
	return string(message)
}

func conversationLookupError(selector string, err error) error {
	_, missing := errors.AsType[*conv.NotFoundError](err)
	if missing || status.Code(err) == codes.NotFound {
		lookup := conv.NotFoundError{
			Selector: selector,
			Reason:   conv.RequestNotFoundReasonUnspecified,
			Fresh:    false,
		}

		return conversationNotFoundError(lookup.UserMessage())
	}

	return err
}

func logOperationError(ctx context.Context, operation string, err error) error {
	slog.WarnContext(
		ctx,
		"clispec.operation.failed",
		"concern",
		"cli.conversation",
		"component",
		"clispec",
		"operation",
		operation,
		"err",
		err,
	)

	return fmt.Errorf("%s: %w", operation, err)
}

// logFail emits a surface-correct warning event and returns the wrapped error.
// The terminal surfaces the returned error; the MCP adapter returns it as tool
// text.
func logFail(ctx context.Context, surface Surface, shortEvent, operation string, err error) error {
	switch surface {
	case SurfaceMCP:
		slog.WarnContext(
			ctx,
			"mcp.conversation."+shortEvent,
			"concern",
			"mcp.server.context",
			"component",
			"mcpserver",
			"operation",
			operation,
			"err",
			err,
		)
	case SurfaceCLI:
		fallthrough
	default:
		slog.WarnContext(
			ctx,
			"cli.conversation."+shortEvent,
			"concern",
			"cli.conversation",
			"component",
			"cli",
			"operation",
			operation,
			"err",
			err,
		)
	}

	return fmt.Errorf("%s: %w", operation, err)
}

func shortPath(path string) string {
	return homedir.Contract(path)
}

// unknownTimestampText is the text shown for an unknown match timestamp.
const unknownTimestampText = "unknown"

// matchTimestampText formats a match timestamp or returns the unknown label.
func matchTimestampText(stamp time.Time) string {
	if stamp.IsZero() {
		return unknownTimestampText
	}

	return stamp.Format("2006-01-02 15:04 MST")
}
