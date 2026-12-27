package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	clydev1 "goodkind.io/clyde/api/clyde/v1"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/conversation"
	"goodkind.io/clyde/internal/providerid"
	"goodkind.io/clyde/internal/tokencount"
	"goodkind.io/clyde/internal/util"
)

// controlStreamChunkBytes is the payload size of one streamed control-leg chunk.
// It sits well under the gRPC default max message size so a large transcript or
// export crosses the wire as many small frames instead of one oversized message.
const controlStreamChunkBytes = 256 << 10

// StreamConversation resolves one conversation, renders its transcript as plain
// text, and streams that text in bounded chunks so a large transcript is not
// capped by the gRPC max message size. The payload is identical to the unary
// GetConversation text; only the transport differs.
func (s *controlServer) StreamConversation(
	req *clydev1.GetConversationRequest,
	stream grpc.ServerStreamingServer[clydev1.ConversationChunk],
) error {
	ctx := stream.Context()
	client, _ := peer.FromContext(ctx)
	record, err := s.index.Resolve(ctx, req.GetConversationId())
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.stream_conversation.resolve_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"peer",
			peerString(client),
			"conversation_id",
			req.GetConversationId(),
			"err",
			err,
		)

		return status.Errorf(codes.NotFound, "resolve conversation: %v", err)
	}

	text, err := s.index.RenderPlainText(record, int(req.GetLastN()))
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.stream_conversation.render_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"peer",
			peerString(client),
			"conversation_id",
			record.ID,
			"err",
			err,
		)

		return status.Errorf(codes.Internal, "render conversation: %v", err)
	}

	return streamTextChunks(stream, text)
}

// StreamConversationContext resolves one conversation, renders the messages
// around a center point as plain text, and streams that text in bounded chunks.
// The payload is identical to the unary GetConversationContext text.
func (s *controlServer) StreamConversationContext(
	req *clydev1.GetConversationContextRequest,
	stream grpc.ServerStreamingServer[clydev1.ConversationChunk],
) error {
	ctx := stream.Context()
	client, _ := peer.FromContext(ctx)
	record, err := s.index.Resolve(ctx, req.GetConversationId())
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.stream_context.resolve_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"peer",
			peerString(client),
			"conversation_id",
			req.GetConversationId(),
			"err",
			err,
		)

		return status.Errorf(codes.NotFound, "resolve conversation: %v", err)
	}

	text, err := s.index.ContextWindowText(
		record,
		req.GetTimestamp(),
		int(req.GetMessageIndex()),
		int(req.GetBefore()),
		int(req.GetAfter()),
		req.GetLoadRules(),
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.stream_context.render_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"peer",
			peerString(client),
			"conversation_id",
			record.ID,
			"err",
			err,
		)

		return status.Errorf(codes.Internal, "render context: %v", err)
	}

	return streamTextChunks(stream, text)
}

// StreamExportTranscript resolves one conversation, exports its body, and streams
// the body in bounded byte chunks. The payload is identical to the unary
// ExportTranscript body.
func (s *controlServer) StreamExportTranscript(
	req *clydev1.ExportTranscriptRequest,
	stream grpc.ServerStreamingServer[clydev1.ExportChunk],
) error {
	if strings.TrimSpace(req.GetConversationId()) == "" {
		return status.Error(codes.InvalidArgument, "conversation selector is required")
	}

	ctx := stream.Context()
	client, _ := peer.FromContext(ctx)
	record, err := s.index.ResolveForExport(ctx, req.GetConversationId())
	if err != nil {
		level := slog.LevelWarn
		code := codes.Internal
		message := fmt.Sprintf("resolve conversation: %v", err)
		if missing, ok := errors.AsType[*conversation.NotFoundError](err); ok {
			level = slog.LevelDebug
			code = codes.NotFound
			message = missing.UserMessage()
		}

		slog.Log(
			ctx,
			level,
			"daemon.stream_export.resolve_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"peer",
			peerString(client),
			"conversation_id",
			req.GetConversationId(),
			"err",
			err,
		)

		return status.Error(code, message)
	}

	options := conversation.ExportOptions{
		Format:       conversation.ExportFormat(req.GetFormat()),
		HistoryStart: int(req.GetHistoryStart()),
		Roles:        req.GetRoles(),
		LastN:        int(req.GetLastN()),
		MaxLines:     int(req.GetMaxLines()),
		MaxTokens:    req.GetMaxTokens(),
		TokenModel:   req.GetTokenModel(),
		Whitespace:   conversation.WhitespaceMode(req.GetWhitespace()),
		Content:      contentKindSetFromExportRequest(req),
		Compaction: conversation.CompactionExportOptions{
			IncludeSelector: req.GetIncludeCompactions(),
			FullHistory:     req.GetFullHistory(),
		},
	}
	body, summary, err := s.index.ExportWithSummary(record, options)
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.stream_export.failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"peer",
			peerString(client),
			"conversation_id",
			record.ID,
			"err",
			err,
		)

		return status.Errorf(codes.Internal, "export transcript: %v", err)
	}

	result, err := finalizeExportBody(ctx, body, options, record, s.exportTokens)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "max tokens: %v", err)
	}

	result.Summary = &summary

	return streamExportChunks(stream, s.index, result, len(options.Roles) > 0)
}

// Names of the environment variables holding the provider count-API keys, plus
// endpoints. Environment values override configured key files.
const (
	envAnthropic      = "CLYDE_ANTHROPIC_API_KEY"
	envOpenAI         = "CLYDE_OPENAI_API_KEY"
	openAICountURL    = "https://api.openai.com/v1/responses/input_tokens"
	exactCountTimeout = 30 * time.Second
)

// exportTokenConfig holds the resolved configuration for the --max-tokens cap:
// local estimator tuning, the Anthropic count endpoint derived from the adapter
// config, and whether the exact provider APIs may be called.
type exportTokenConfig struct {
	httpClient       *http.Client
	anthropicURL     string
	anthropicVersion string
	openAIURL        string
	exactEnabled     bool
	anthropicAPIKey  string
	openAIAPIKey     string
	settings         tokencount.Settings
}

// newExportTokenConfig derives the export token-cap configuration from the
// daemon config. The Anthropic count endpoint is the sibling of the adapter's
// messages URL.
func newExportTokenConfig(cfg *config.Config) (exportTokenConfig, error) {
	anthropicAPIKey, err := readExportAPIKey(
		envAnthropic,
		"export.anthropic_api_key_file",
		cfg.Export.AnthropicAPIKeyFile,
	)
	if err != nil {
		return exportTokenConfig{}, err
	}

	openAIAPIKey, err := readExportAPIKey(
		envOpenAI,
		"export.openai_api_key_file",
		cfg.Export.OpenAIAPIKeyFile,
	)
	if err != nil {
		return exportTokenConfig{}, err
	}

	anthropicURL := ""
	if messagesURL := cfg.Adapter.Anthropic.OAuth.MessagesURL; messagesURL != "" {
		anthropicURL = messagesURL + "/count_tokens"
	}

	exactEnabled := true
	if cfg.Export.ExactTokenCount != nil {
		exactEnabled = *cfg.Export.ExactTokenCount
	}

	safety := cfg.Export.TokenSafetyFactor
	if safety <= 0 {
		safety = tokencount.DefaultSafetyFactor
	}

	charsPerToken := cfg.Export.HeuristicCharsPerToken
	if charsPerToken <= 0 {
		charsPerToken = tokencount.DefaultCharsPerToken
	}

	return exportTokenConfig{
		httpClient:       &http.Client{Timeout: exactCountTimeout},
		anthropicURL:     anthropicURL,
		anthropicVersion: cfg.Adapter.Anthropic.OAuth.AnthropicVersion,
		openAIURL:        openAICountURL,
		exactEnabled:     exactEnabled,
		anthropicAPIKey:  anthropicAPIKey,
		openAIAPIKey:     openAIAPIKey,
		settings: tokencount.Settings{
			SafetyFactor:  safety,
			CharsPerToken: charsPerToken,
		},
	}, nil
}

func readExportAPIKey(
	environmentName string,
	fieldName string,
	configuredPath string,
) (string, error) {
	if value := os.Getenv(environmentName); value != "" {
		return value, nil
	}

	if configuredPath == "" {
		return "", nil
	}

	contents, err := os.ReadFile(configuredPath)
	if err != nil {
		return "", fmt.Errorf("read %s: configured file is unavailable", fieldName)
	}

	value := strings.TrimSpace(string(contents))
	if value == "" {
		return "", fmt.Errorf("read %s: configured file is empty", fieldName)
	}

	return value, nil
}

// ExportResult contains the rendered body and the available export summary.
type ExportResult struct {
	Body      []byte
	Tokens    *tokencount.Estimate
	Truncated bool
	// Original is the size before the token cap, set only when Truncated.
	Original *ExportSize
	Summary  *conversation.ExportSummary
}

// ExportSize is the size of an export body. Tokens is zero without an exact
// count.
type ExportSize struct {
	Lines  int
	Chars  int
	Bytes  int
	Tokens int
}

func measureExport(
	ctx context.Context,
	body []byte,
	exact tokencount.ExactCounter,
	model string,
) *ExportSize {
	size := &ExportSize{
		Lines:  util.CountLines(body),
		Chars:  utf8.RuneCount(body),
		Bytes:  len(body),
		Tokens: 0,
	}
	if exact == nil {
		return size
	}

	tokens, err := exact.Count(ctx, string(body), model)
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.stream_export.original_count_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"model",
			model,
			"err",
			err,
		)

		return size
	}

	size.Tokens = tokens

	return size
}

type exactCounterBuilder func(tokencount.Family) (tokencount.ExactCounter, string)

// capExportBodyTokens caps a rendered export body to the max_tokens budget,
// keeping the tail, and counts the result with the exact counter. The tokenizer
// family and model come from the conversation record; a non-empty tokenModel
// overrides the model.
func capExportBodyTokens(
	ctx context.Context,
	body []byte,
	maxTokens string,
	tokenModel string,
	record conversation.Record,
	cfg exportTokenConfig,
	buildExact exactCounterBuilder,
) (ExportResult, error) {
	budget, err := parseExportBudget(ctx, maxTokens, record)
	if err != nil {
		return ExportResult{
			Body:      nil,
			Tokens:    nil,
			Truncated: false,
			Original:  nil,
			Summary:   nil,
		}, err
	}

	spec := specForExport(record, tokenModel, cfg.settings)
	family := spec.Family
	if family == tokencount.FamilyUnknown {
		family = tokencount.FamilyFromModel(spec.Model)
	}

	exact, unavailable := buildExact(family)
	if exact != nil && spec.Model == "" {
		exact, unavailable = nil, "conversation model is empty"
	}

	if unavailable != "" {
		slog.WarnContext(
			ctx,
			"daemon.stream_export.exact_count_unavailable",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"conversation_id",
			record.ID,
			"reason",
			unavailable,
		)
	}

	local := tokencount.LocalCounter(spec.Family, spec.Model, cfg.settings)
	capped := capExportText(ctx, string(body), budget, local, exact, spec.Model)
	if exact != nil && capped.ExactTokens == 0 && capped.Err == nil && capped.Body != "" {
		capped.ExactTokens, capped.Err = exact.Count(ctx, capped.Body, spec.Model)
	}

	var original *ExportSize
	if capped.Truncated {
		original = measureExport(ctx, body, exact, spec.Model)
	}

	if capped.Err != nil {
		slog.WarnContext(
			ctx,
			"daemon.stream_export.exact_count_failed",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"conversation_id",
			record.ID,
			"model",
			spec.Model,
			"err",
			capped.Err,
		)
	}

	result := ExportResult{
		Body:      []byte(capped.Body),
		Tokens:    nil,
		Truncated: capped.Truncated,
		Original:  original,
		Summary:   nil,
	}
	if capped.ExactTokens > 0 {
		result.Tokens = &tokencount.Estimate{
			Tokenizer: exact.Tokenizer(),
			Tokens:    capped.ExactTokens,
		}
	}

	return result, nil
}

func parseExportBudget(
	ctx context.Context,
	maxTokens string,
	record conversation.Record,
) (int, error) {
	if maxTokens == "" {
		return 0, nil
	}

	budget, err := util.ParseHumanCount(maxTokens)
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.stream_export.max_tokens_invalid",
			"concern",
			"process.daemon.lifecycle",
			"component",
			"daemon",
			"conversation_id",
			record.ID,
			"max_tokens",
			maxTokens,
			"err",
			err,
		)

		return 0, fmt.Errorf("parse max tokens: %w", err)
	}

	return budget, nil
}

func capExportText(
	ctx context.Context,
	text string,
	budget int,
	local tokencount.Counter,
	exact tokencount.ExactCounter,
	model string,
) tokencount.ExactCapResult {
	if budget <= 0 {
		return tokencount.ExactCapResult{Body: text, Truncated: false, ExactTokens: 0, Err: nil}
	}

	if exact == nil {
		capped, _, truncated := tokencount.CapToLastTokens(text, budget, local)

		return tokencount.ExactCapResult{
			Body:        capped,
			Truncated:   truncated,
			ExactTokens: 0,
			Err:         nil,
		}
	}

	return tokencount.CapToLastTokensExact(ctx, text, budget, local, exact, model)
}

func (cfg exportTokenConfig) buildExactCounter(
	family tokencount.Family,
) (tokencount.ExactCounter, string) {
	if !cfg.exactEnabled {
		return nil, ""
	}

	switch family {
	case tokencount.FamilyClaude:
		if cfg.anthropicAPIKey == "" || cfg.anthropicURL == "" {
			return nil, "anthropic api key or count url is not configured"
		}

		return tokencount.NewAnthropicExactCounter(
			cfg.httpClient,
			cfg.anthropicAPIKey,
			cfg.anthropicURL,
			cfg.anthropicVersion,
		), ""
	case tokencount.FamilyGPT:
		if cfg.openAIAPIKey == "" {
			return nil, "openai api key is not configured"
		}

		return tokencount.NewOpenAIExactCounter(cfg.httpClient, cfg.openAIAPIKey, cfg.openAIURL), ""
	case tokencount.FamilyUnknown, tokencount.FamilyGemini:
		return nil, ""
	default:
		return nil, ""
	}
}

func finalizeExportBody(
	ctx context.Context,
	body []byte,
	options conversation.ExportOptions,
	record conversation.Record,
	cfg exportTokenConfig,
) (ExportResult, error) {
	return capExportBodyTokens(
		ctx,
		body,
		options.MaxTokens,
		options.TokenModel,
		record,
		cfg,
		cfg.buildExactCounter,
	)
}

// tokenFamilyForProvider maps a conversation provider to the tokenizer family
// used to count its transcript. Unmapped providers fall back to model inference.
func tokenFamilyForProvider(provider conversation.Provider) tokencount.Family {
	switch provider {
	case conversation.ProviderClaude:
		return tokencount.FamilyClaude
	case conversation.ProviderCodex:
		return tokencount.FamilyGPT
	case providerid.ProviderGemini:
		return tokencount.FamilyGemini
	case providerid.ProviderUnspecified,
		providerid.ProviderAnthropic,
		providerid.ProviderOpenAICompat,
		providerid.ProviderMITM,
		providerid.ProviderArtifact,
		providerid.ProviderCursor,
		providerid.ProviderConductor,
		providerid.ProviderZed,
		providerid.ProviderCopilot:
		fallthrough
	default:
		return tokencount.FamilyUnknown
	}
}

// specForExport selects the local tokenizer used to count an export body. A
// non-empty tokenModel overrides the conversation model and re-infers family.
func specForExport(
	record conversation.Record,
	tokenModel string,
	settings tokencount.Settings,
) tokencount.Spec {
	family := tokenFamilyForProvider(record.Provider)
	model := record.Model
	if tokenModel != "" {
		family = tokencount.FamilyUnknown
		model = tokenModel
	}

	return tokencount.Spec{Family: family, Model: model, Settings: settings}
}

// ExportTokenSpec resolves the conversation and returns the local tokenizer spec
// used to count its export body. Callers that cannot resolve the conversation
// omit the token clause from copy and write confirmations.
func ExportTokenSpec(
	ctx context.Context,
	conversationID string,
	tokenModel string,
) (*tokencount.Spec, error) {
	index := newLocalConversationIndex()
	record, err := index.ResolveForExport(ctx, conversationID)
	if err != nil {
		slog.WarnContext(
			ctx,
			"daemon.conversation_export.token_spec_resolve_failed",
			"concern",
			"conversation.export",
			"component",
			"daemon",
			"conversation_id",
			conversationID,
			"err",
			err,
		)

		return nil, fmt.Errorf("resolve conversation: %w", err)
	}

	spec := specForExport(record, tokenModel, exportTokenSettings())

	return &spec, nil
}

func exportTokenSettings() tokencount.Settings {
	cfg, err := config.LoadGlobalOrDefault()
	if err != nil {
		return tokencount.Settings{SafetyFactor: 0, CharsPerToken: 0}
	}

	return tokencount.Settings{
		SafetyFactor:  cfg.Export.TokenSafetyFactor,
		CharsPerToken: cfg.Export.HeuristicCharsPerToken,
	}
}

// streamTextChunks sends text as a sequence of ConversationChunk frames, each at
// most controlStreamChunkBytes bytes. An empty payload sends no frames, which the
// reassembler reads as an empty string.
func streamTextChunks(
	stream grpc.ServerStreamingServer[clydev1.ConversationChunk],
	text string,
) error {
	body := []byte(text)
	for offset := 0; offset < len(body); offset += controlStreamChunkBytes {
		end := min(offset+controlStreamChunkBytes, len(body))
		if err := stream.Send(&clydev1.ConversationChunk{Text: body[offset:end]}); err != nil {
			slog.WarnContext(
				stream.Context(),
				"daemon.stream_text.send_failed",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"err",
				err,
			)

			return status.Errorf(codes.Internal, "stream conversation chunk: %v", err)
		}
	}

	return nil
}

// newExportChunk creates a frame for one slice of the rendered export.
func newExportChunk(body []byte) *clydev1.ExportChunk {
	return &clydev1.ExportChunk{
		Body:           body,
		ExactTokens:    0,
		Tokenizer:      "",
		Truncated:      false,
		OriginalLines:  0,
		OriginalChars:  0,
		OriginalBytes:  0,
		OriginalTokens: 0,
		Summary:        nil,
		RolesFiltered:  false,
	}
}

func setExportChunkStats(chunk *clydev1.ExportChunk, result ExportResult) {
	chunk.Truncated = result.Truncated
	if result.Tokens != nil {
		chunk.ExactTokens = int64(result.Tokens.Tokens)
		chunk.Tokenizer = result.Tokens.Tokenizer
	}

	if result.Original != nil {
		chunk.OriginalLines = int64(result.Original.Lines)
		chunk.OriginalChars = int64(result.Original.Chars)
		chunk.OriginalBytes = int64(result.Original.Bytes)
		chunk.OriginalTokens = int64(result.Original.Tokens)
	}
}

// streamExportChunks sends the body in bounded frames. The final frame also
// reports token statistics and the conversation summary when available.
func streamExportChunks(
	stream grpc.ServerStreamingServer[clydev1.ExportChunk],
	index *conversation.Index,
	result ExportResult,
	rolesFiltered bool,
) error {
	body := result.Body
	chunks := []*clydev1.ExportChunk{}

	for offset := 0; offset < len(body); offset += controlStreamChunkBytes {
		end := min(offset+controlStreamChunkBytes, len(body))
		chunks = append(chunks, newExportChunk(body[offset:end]))
	}

	if result.Tokens != nil || result.Truncated || result.Summary != nil || rolesFiltered {
		if len(chunks) == 0 {
			chunks = append(chunks, newExportChunk(nil))
		}

		chunks[0].RolesFiltered = rolesFiltered
		last := chunks[len(chunks)-1]
		setExportChunkStats(last, result)
		if result.Summary != nil {
			last.Summary = protoExportSummary(stream.Context(), index, *result.Summary)
		}
	}

	for _, chunk := range chunks {
		if err := stream.Send(chunk); err != nil {
			slog.WarnContext(
				stream.Context(),
				"daemon.stream_export.send_failed",
				"concern",
				"process.daemon.lifecycle",
				"component",
				"daemon",
				"err",
				err,
			)

			return status.Errorf(codes.Internal, "stream export chunk: %v", err)
		}
	}

	return nil
}
