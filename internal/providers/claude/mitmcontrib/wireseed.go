package mitmcontrib

import (
	"net/http"
	"strings"

	"goodkind.io/clyde/internal/providerid"
	"goodkind.io/clyde/internal/wireseed"
)

const (
	claudeMessagesURL     = "https://api.anthropic.com/v1/messages"
	claudeCLIUserAgent    = "claude-cli/2.1.337 (external, cli)"
	claudeSDKCLIUserAgent = "claude-cli/2.1.337 (external, sdk-cli)"
)

type claudeSeedFlavor struct {
	userAgent  string
	dispatchID bool
	betas      []string
	bodyKeys   []string
	models     []string
}

// WireSeed returns the built-in Claude Code request shapes for an empty
// wire baseline.
//
// The shapes record the Claude Code identity headers, beta flags, body keys,
// and models captured for each interactive flavor, without billing
// attestations or tool lists.
//
// Example:
//
//	seed := mitmcontrib.WireSeed()
//	fmt.Println(seed.Provider, len(seed.Shapes) > 0) // claude true
func WireSeed() wireseed.Seed {
	return wireseed.Seed{Provider: providerid.ProviderClaude.String(), Shapes: claudeSeedShapes()}
}

func claudeSeedShapes() []wireseed.Shape {
	var shapes []wireseed.Shape

	for _, flavor := range claudeSeedFlavors {
		for _, model := range flavor.models {
			shapes = append(
				shapes,
				wireseed.Shape{
					Method:   http.MethodPost,
					URL:      claudeMessagesURL,
					Headers:  flavor.headers(),
					BodyKeys: flavor.bodyKeys,
					Model:    model,
				},
			)
		}
	}

	return shapes
}

func (f claudeSeedFlavor) headers() []wireseed.Header {
	headers := []wireseed.Header{
		{Name: "User-Agent", Value: f.userAgent},
		{Name: "Anthropic-Version", Value: "2023-06-01"},
		{Name: "Anthropic-Beta", Value: strings.Join(f.betas, ",")},
		{Name: "Anthropic-Dangerous-Direct-Browser-Access", Value: "true"},
		{Name: "X-App", Value: "cli"},
		{Name: "X-Stainless-Arch", Value: "arm64"},
		{Name: "X-Stainless-Lang", Value: "js"},
		{Name: "X-Stainless-Os", Value: "MacOS"},
		{Name: "X-Stainless-Package-Version", Value: "0.128.0"},
		{Name: "X-Stainless-Runtime", Value: "node"},
		{Name: "X-Stainless-Runtime-Version", Value: "v26.12.1"},
	}
	if f.dispatchID {
		headers = append(headers, wireseed.Header{Name: "Anthropic-Dispatch-Id", Value: "v2d"})
	}

	return headers
}

const (
	seedBetaAdvancedToolUse20251120              = "advanced-tool-use-2025-11-20"
	seedBetaAdvisorTool20260301                  = "advisor-tool-2026-03-01"
	seedBetaAfkMode20260131                      = "afk-mode-2026-01-31"
	seedBetaCacheDiagnosis20260407               = "cache-diagnosis-2026-04-07"
	seedBetaClaudeCode20250219                   = "claude-code-20250219"
	seedBetaClaudeCodeSideQuery20260929          = "claude-code-side-query-2026-09-29"
	seedBetaContextManagement20250627            = "context-management-2025-06-27"
	seedBetaDangerousToolUse20260903             = "dangerous-tool-use-2026-09-03"
	seedBetaEffort20251124                       = "effort-2025-11-24"
	seedBetaExtendedCacheTTL20250411             = "extended-cache-ttl-2025-04-11"
	seedBetaFallbackCredit20260601               = "fallback-credit-2026-06-01"
	seedBetaInlineTools20260915                  = "inline-tools-2026-09-15"
	seedBetaInterleavedThinking20250514          = "interleaved-thinking-2025-05-14"
	seedBetaMessageThreads20260812               = "message-threads-2026-08-12"
	seedBetaMidConversationSystemClearAt20260821 = "mid-conversation-system-clear-at-2026-08-21"
	seedBetaMidConversationToolChanges20260701   = "mid-conversation-tool-changes-2026-07-01"
	seedBetaOauth20250420                        = "oauth-2025-04-20"
	seedBetaPerTurnControl20260701               = "per-turn-control-2026-07-01"
	seedBetaPromptCachingScope20260105           = "prompt-caching-scope-2026-01-05"
	seedBetaStructuredOutputs20251215            = "structured-outputs-2025-12-15"
	seedBetaThinkingBindingControls20260801      = "thinking-binding-controls-2026-08-01"
	seedBetaThinkingTokenCount20260513           = "thinking-token-count-2026-05-13"
	seedBetaTokenCounting20241101                = "token-counting-2024-11-01"
)

const (
	seedBodyKeyContextManagement = "context_management"
	seedBodyKeyDataFlow          = "data_flow"
	seedBodyKeyDiagnostics       = "diagnostics"
	seedBodyKeyMaxTokens         = "max_tokens"
	seedBodyKeyMessages          = "messages"
	seedBodyKeyMetadata          = "metadata"
	seedBodyKeyModel             = "model"
	seedBodyKeyOutputConfig      = "output_config"
	seedBodyKeySafeguards        = "safeguards"
	seedBodyKeyStream            = "stream"
	seedBodyKeySystem            = "system"
	seedBodyKeyThinking          = "thinking"
	seedBodyKeyThread            = "thread"
	seedBodyKeyToolChoice        = "tool_choice"
	seedBodyKeyTools             = "tools"
)

const (
	seedModelClaudeFable5          = "claude-fable-5"
	seedModelClaudeFable51         = "claude-fable-5-1"
	seedModelClaudeFable52         = "claude-fable-5-2"
	seedModelClaudeHaiku4520251001 = "claude-haiku-4-5-20251001"
	seedModelClaudeHaiku55         = "claude-haiku-5-5"
	seedModelClaudeOpus46          = "claude-opus-4-6"
	seedModelClaudeOpus47          = "claude-opus-4-7"
	seedModelClaudeOpus48          = "claude-opus-4-8"
	seedModelClaudeOpus5           = "claude-opus-5"
	seedModelClaudeOpus55          = "claude-opus-5-5"
	seedModelClaudeSonnet46        = "claude-sonnet-4-6"
	seedModelClaudeSonnet5         = "claude-sonnet-5"
	seedModelClaudeSonnet55        = "claude-sonnet-5-5"
)

var claudeSeedFlavors = []claudeSeedFlavor{
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaExtendedCacheTTL20250411,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeFable52,
			seedModelClaudeOpus55,
		},
	},
	{
		userAgent:  claudeSDKCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaAfkMode20260131,
			seedBetaExtendedCacheTTL20250411,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeSonnet5,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaFallbackCredit20260601,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeFable52,
			seedModelClaudeOpus55,
		},
	},
	{
		userAgent:  claudeSDKCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaAfkMode20260131,
			seedBetaExtendedCacheTTL20250411,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeFable5,
			seedModelClaudeOpus48,
			seedModelClaudeOpus5,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: false,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaTokenCounting20241101,
		},
		bodyKeys: []string{
			seedBodyKeyMessages,
			seedBodyKeyModel,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeOpus55,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: false,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaAfkMode20260131,
			seedBetaExtendedCacheTTL20250411,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
		},
		models: []string{
			seedModelClaudeFable52,
			seedModelClaudeOpus55,
		},
	},
	{
		userAgent:  claudeSDKCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaAfkMode20260131,
			seedBetaExtendedCacheTTL20250411,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeOpus46,
			seedModelClaudeOpus47,
			seedModelClaudeSonnet46,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaClaudeCodeSideQuery20260929,
			seedBetaEffort20251124,
			seedBetaStructuredOutputs20251215,
			seedBetaCacheDiagnosis20260407,
		},
		bodyKeys: []string{
			seedBodyKeyDataFlow,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeHaiku55,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaAfkMode20260131,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeOpus55,
		},
	},
	{
		userAgent:  claudeSDKCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaClaudeCode20250219,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaThinkingBindingControls20260801,
			seedBetaExtendedCacheTTL20250411,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeHaiku4520251001,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaAfkMode20260131,
			seedBetaExtendedCacheTTL20250411,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeFable52,
			seedModelClaudeOpus55,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeOpus55,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaClaudeCodeSideQuery20260929,
			seedBetaEffort20251124,
			seedBetaStructuredOutputs20251215,
			seedBetaDangerousToolUse20260903,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyDataFlow,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeHaiku55,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaClaudeCodeSideQuery20260929,
			seedBetaExtendedCacheTTL20250411,
		},
		bodyKeys: []string{
			seedBodyKeyDataFlow,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeySystem,
		},
		models: []string{
			seedModelClaudeHaiku55,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaFallbackCredit20260601,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaExtendedCacheTTL20250411,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeFable52,
			seedModelClaudeOpus55,
		},
	},
	{
		userAgent:  claudeSDKCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaAfkMode20260131,
			seedBetaExtendedCacheTTL20250411,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeFable51,
			seedModelClaudeFable52,
			seedModelClaudeHaiku55,
			seedModelClaudeOpus55,
			seedModelClaudeSonnet55,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
		},
		models: []string{
			seedModelClaudeOpus55,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: false,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaAfkMode20260131,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
		},
		models: []string{
			seedModelClaudeOpus55,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaClaudeCode20250219,
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaAdvancedToolUse20251120,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaThinkingBindingControls20260801,
			seedBetaExtendedCacheTTL20250411,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyContextManagement,
			seedBodyKeyDataFlow,
			seedBodyKeyDiagnostics,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeySafeguards,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyThinking,
			seedBodyKeyThread,
		},
		models: []string{
			seedModelClaudeFable52,
			seedModelClaudeOpus55,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyDataFlow,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyToolChoice,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeHaiku55,
		},
	},
	{
		userAgent:  claudeCLIUserAgent,
		dispatchID: true,
		betas: []string{
			seedBetaOauth20250420,
			seedBetaInterleavedThinking20250514,
			seedBetaContextManagement20250627,
			seedBetaPromptCachingScope20260105,
			seedBetaPerTurnControl20260701,
			seedBetaMidConversationToolChanges20260701,
			seedBetaInlineTools20260915,
			seedBetaAdvisorTool20260301,
			seedBetaThinkingTokenCount20260513,
			seedBetaMidConversationSystemClearAt20260821,
			seedBetaClaudeCodeSideQuery20260929,
			seedBetaEffort20251124,
			seedBetaDangerousToolUse20260903,
			seedBetaCacheDiagnosis20260407,
			seedBetaMessageThreads20260812,
		},
		bodyKeys: []string{
			seedBodyKeyDataFlow,
			seedBodyKeyMaxTokens,
			seedBodyKeyMessages,
			seedBodyKeyMetadata,
			seedBodyKeyModel,
			seedBodyKeyOutputConfig,
			seedBodyKeyStream,
			seedBodyKeySystem,
			seedBodyKeyTools,
		},
		models: []string{
			seedModelClaudeHaiku55,
		},
	},
}
