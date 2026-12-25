package antigravity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/quota"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/adapter/retry"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/clydeingress"
	"goodkind.io/clyde/internal/mitm/capture"
)

var errMissingAuth = errors.New("antigravity requires an OAuth credential source")

const (
	maxStreamRetries   = 2
	maxRetryWait       = 15 * time.Second
	initialBackoffWait = 500 * time.Millisecond
	backoffMultiplier  = 2.0
	backoffJitter      = 0.2
)

var defaultStreamRetryPolicy = retry.Policy{
	Name:                     "antigravity_stream",
	Enabled:                  true,
	MaxAttempts:              maxStreamRetries + 1,
	InitialDelay:             initialBackoffWait,
	MaxDelay:                 maxRetryWait,
	Multiplier:               backoffMultiplier,
	JitterFraction:           backoffJitter,
	RetryWhenResponseStarted: false,
	Match: retry.Matchers{
		Backends:          nil,
		Operations:        nil,
		Statuses:          nil,
		ErrorClasses:      nil,
		ErrorCodes:        nil,
		MessageSubstrings: nil,
	},
}

// Provider executes Gemini requests and translates the upstream response.
type Provider struct {
	auth               provider.AuthLookup
	client             *Client
	projects           *ProjectManager
	versions           *VersionResolver
	configuredVersion  string
	captureStore       *capture.Store
	wireBaseline       *WireBaselineLoader
	now                func() time.Time
	includeThoughts    bool
	usage              quota.Cache
	modelEnums         modelEnumCache
	userInfo           userInfoCache
	aicodeConfig       userInfoCache
	aicodeBaseURL      string
	systemPromptPrefix string
	toolNameMap        map[string]string
	lastGenerationAt   atomic.Int64
}

var _ provider.Provider = (*Provider)(nil)

// ProviderOption configures an optional Antigravity dependency.
type ProviderOption struct {
	capture *capture.Store
}

// WithCaptureStore enables generation HTTP capture when the store records.
//
// Capture redacts credentials before writing an exchange to the store.
//
// Results:
//   - option: attaches the capture store to the Antigravity HTTP client.
func WithCaptureStore(store *capture.Store) ProviderOption {
	return ProviderOption{capture: store}
}

// NewProvider constructs the Antigravity adapter backend.
//
// The daemon supplies authentication, client configuration selects the
// upstream origin, and a lazy resolver provides the User-Agent version.
//
// Results:
//   - provider: configured backend ready to execute Gemini requests.
//   - error: missing auth source or invalid base URL.
func NewProvider(deps provider.Deps, options ...ProviderOption) (*Provider, error) {
	if deps.Auth == nil {
		return nil, errMissingAuth
	}

	settings := deps.Config.Antigravity
	var captureStore *capture.Store

	for _, option := range options {
		captureStore = option.capture
	}

	client, err := NewClient(ClientOptions{
		BaseURL:    settings.ResolvedBaseURL(),
		HTTPClient: deps.HTTPClient,
		Capture:    captureStore,
	})
	if err != nil {
		slog.Warn("adapter.antigravity.client_init_failed")

		return nil, fmt.Errorf("initialize Antigravity HTTP client: %w", err)
	}

	now := deps.Now
	if now == nil {
		now = clock.Now
	}

	versions := NewVersionResolver(VersionResolverOptions{
		ConfiguredVersion: settings.ClientVersion,
		PlistPath:         "",
		ManifestURL:       "",
		HTTPClient:        nil,
		ReadPlist:         nil,
		Now:               now,
		CacheTTL:          0,
	})

	aicodeBaseURL := strings.TrimRight(strings.TrimSpace(settings.AICodeBaseURL), "/")
	if aicodeBaseURL == "" && strings.TrimSpace(settings.BaseURL) == "" {
		aicodeBaseURL = defaultAICodeBaseURL
	}

	instance := &Provider{
		auth:              deps.Auth,
		client:            client,
		projects:          nil,
		versions:          versions,
		configuredVersion: strings.TrimSpace(settings.ClientVersion),
		captureStore:      captureStore,
		wireBaseline:      NewWireBaselineLoader(),
		now:               now,
		includeThoughts:   settings.Reasoning.ResolvedIncludeThoughts(),
		usage:             quota.Cache{},
		modelEnums: modelEnumCache{
			mu:        sync.Mutex{},
			enums:     nil,
			fetchedAt: time.Time{},
			failedAt:  time.Time{},
		},
		userInfo: userInfoCache{
			mu:      sync.Mutex{},
			fetched: nil,
			failed:  nil,
		},
		aicodeConfig: userInfoCache{
			mu:      sync.Mutex{},
			fetched: nil,
			failed:  nil,
		},
		aicodeBaseURL:      aicodeBaseURL,
		systemPromptPrefix: strings.TrimSpace(settings.SystemPromptPrefix),
		toolNameMap:        normalizeToolNameMap(settings.ToolNameMap),
		lastGenerationAt:   atomic.Int64{},
	}
	instance.projects = NewProjectManager(ProjectManagerOptions{
		HTTPClient: client.httpClient,
		BaseURL:    client.baseURL,
		Project:    settings.Project,
		Logger:     deps.Logger,
		HeadersFunc: func(ctx context.Context) http.Header {
			headers, headerErr := instance.outboundHeaders(ctx, "")
			if headerErr != nil {
				return nil
			}

			return headers
		},
	})

	return instance, nil
}

// ID returns the resolver identity for the Antigravity backend.
//
// The adapter keys its provider registry on this identifier.
//
// Results:
//   - identifier: always returns resolver.ProviderAntigravity.
func (p *Provider) ID() resolver.ProviderID { return resolver.ProviderAntigravity }

// AcceptsProjectedResponses enables incremental input decoding.
//
// Code Assist retries reuse the encoded provider request.
//
// Results:
//   - enabled: true for this provider.
func (p *Provider) AcceptsProjectedResponses() bool { return true }

// Execute sends a resolved Gemini request and emits normalized stream events.
//
// Execute validates the request before reading credentials or calling
// Code Assist.
//
// Results:
//   - result: accumulated usage, tool metadata, finish reason, and trace ID.
//   - error: validation, auth, project lookup, HTTP, or stream failure.
func (p *Provider) Execute(
	ctx context.Context,
	request resolver.ResolvedRequest,
	writer provider.EventWriter,
) (provider.Result, error) {
	var result provider.Result

	body, err := BuildGenerateContent(request, p.includeThoughts)
	if err != nil {
		return result, err
	}

	toolMapper := buildToolNameMapper(p.toolNameMap, body)
	toolMapper.applyToRequest(&body)
	applySystemPromptPrefix(&body, p.systemPromptPrefix)
	p.lastGenerationAt.Store(p.now().UnixNano())

	token, fingerprint, err := p.authorization(ctx)
	if err != nil {
		return result, err
	}

	project, err := p.projects.Project(
		ctx,
		Credential{
			AccessToken:  token,
			RefreshToken: "",
			ExpiresAt:    time.Time{},
			Fingerprint:  fingerprint,
		},
	)
	if err != nil {
		return result, err
	}

	conversationID := strings.TrimSpace(request.Cursor.ConversationID)
	if conversationID == "" {
		conversationID = clydeingress.ChatKey(request.Correlation)
	}

	if conversationID == "" {
		conversationID = request.RequestID
	}

	headers, identity, err := p.streamOutboundHeaders(ctx, project)
	if err != nil {
		return result, err
	}

	envelopeConversationID := conversationID
	trajectoryID := ""
	sessionID := conversationID
	if identity.HasRequestLabels {
		envelopeConversationID = cliUUID(conversationID)
		trajectoryID = cliUUID("trajectory:" + conversationID)
		sessionID = cliSessionID(conversationID)
	}

	p.ensureUserInfo(ctx, identity, token, fingerprint)
	p.ensureAICodeConfig(ctx, identity, token, fingerprint)
	modelEnum := p.resolveModelEnum(ctx, identity, request.Model, token, fingerprint)

	envelope, err := NewCodeAssistEnvelope(
		body,
		EnvelopeMetadata{
			Model:          request.Model,
			Project:        project,
			ConversationID: envelopeConversationID,
			SessionID:      sessionID,
			UnixMillis:     p.now().UnixMilli(),
			UUID:           trajectoryID,
			Step:           len(body.Contents),
			Labels: buildLabelsFromIdentity(
				identity,
				request.Model,
				modelEnum,
				request.RequestID,
			),
		},
	)
	if err != nil {
		return result, err
	}

	response, err := p.openStream(ctx, token, envelope, headers)
	if err != nil {
		return result, err
	}
	defer response.Body.Close()

	streamWriter := writer
	if toolMapper.active() && writer != nil {
		streamWriter = toolMapper.newEventWriter(writer)
	}

	streamResult, err := ReadStream(ctx, response.Body, streamWriter)
	toolMapper.restoreResult(&streamResult)

	return streamResult, err
}

func (p *Provider) openStream(
	ctx context.Context,
	token string,
	envelope CodeAssistEnvelope,
	headers http.Header,
) (*http.Response, error) {
	prepared, err := prepareStream(ctx, token, envelope, headers)
	if err != nil {
		return nil, err
	}

	var lastErr error

	for attempt := range maxStreamRetries + 1 {
		response, err := p.client.streamPrepared(ctx, prepared)
		if err == nil {
			return response, nil
		}

		lastErr = err

		var upstream *UpstreamError
		if !errors.As(err, &upstream) {
			return nil, err
		}

		if upstream.Status == http.StatusTooManyRequests &&
			authprofile.HasFallbackProfileFromContext(ctx) {
			slog.DebugContext(
				ctx,
				"adapter.antigravity.stream_retry_yielded_to_fallback",
				"status",
				upstream.Status,
				"code",
				upstream.Code,
			)

			return nil, err
		}

		delay, shouldRetry := streamRetryDelay(attempt, upstream)
		if !shouldRetry {
			return nil, err
		}

		slog.DebugContext(
			ctx,
			"adapter.antigravity.stream_retry",
			"attempt",
			attempt+1,
			"status",
			upstream.Status,
			"code",
			upstream.Code,
			"delay_ms",
			delay.Milliseconds(),
		)

		if sleepErr := retry.Sleep(ctx, delay); sleepErr != nil {
			slog.WarnContext(
				ctx,
				"adapter.antigravity.stream_retry_interrupted",
				"attempt",
				attempt+1,
				"err",
				sleepErr,
			)

			return nil, fmt.Errorf("wait for Antigravity stream retry: %w", sleepErr)
		}
	}

	return nil, lastErr
}

func streamRetryDelay(attempt int, upstream *UpstreamError) (time.Duration, bool) {
	if upstream == nil || !upstream.Retryable || attempt >= maxStreamRetries {
		return 0, false
	}

	if upstream.RetryAfter > maxRetryWait {
		return 0, false
	}

	if upstream.RetryAfter > 0 {
		return upstream.RetryAfter, true
	}

	delay := defaultStreamRetryPolicy.DelayForAttempt(attempt+1, nil)
	delay = min(delay, maxRetryWait)

	return delay, true
}

func (p *Provider) outboundHeaders(ctx context.Context, project string) (http.Header, error) {
	headers, _, err := p.resolveHeadersAndIdentity(ctx, project)

	return headers, err
}

func (p *Provider) streamOutboundHeaders(
	ctx context.Context,
	project string,
) (http.Header, WireIdentity, error) {
	headers, identity, err := p.resolveHeadersAndIdentity(ctx, project)
	if err != nil {
		var zero WireIdentity

		return nil, zero, err
	}

	if strings.EqualFold(identity.ContentEncoding, contentEncodingGzip) {
		headers.Set(outboundContentEncoding, contentEncodingGzip)
	}

	return headers, identity, nil
}

func (p *Provider) resolveHeadersAndIdentity(
	ctx context.Context,
	project string,
) (http.Header, WireIdentity, error) {
	var zero WireIdentity

	version, err := p.versions.Resolve(ctx)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.client_version_failed", "err", err)

		return nil, zero, fmt.Errorf("resolve Antigravity client version: %w", err)
	}

	if p.configuredVersion != "" || p.wireBaseline == nil || p.captureStore == nil {
		return CodeAssistHeaders(ClientUserAgent(version)), zero, nil
	}

	headers, identity := p.resolveBaselineHeadersAndIdentity(ctx, version, project)

	return headers, identity, nil
}

func (p *Provider) resolveBaselineHeadersAndIdentity(
	ctx context.Context,
	version string,
	project string,
) (http.Header, WireIdentity) {
	var zero WireIdentity

	identity, err := p.wireBaseline.Load(ctx, p.captureStore)
	if err != nil {
		return CodeAssistHeaders(ClientUserAgent(version)), zero
	}

	return mergeWireIdentityHeaders(identity, version, project), identity
}

func buildLabelsFromIdentity(
	identity WireIdentity,
	model string,
	modelEnum string,
	executionID string,
) *CodeAssistLabels {
	if !identity.HasRequestLabels {
		return nil
	}

	normalizedExecID := strings.TrimSpace(executionID)
	if normalizedExecID != "" {
		normalizedExecID = cliUUID(normalizedExecID)
	}

	lowerModel := strings.ToLower(strings.TrimSpace(model))
	usedClaude := labelBoolFalse
	if strings.HasPrefix(lowerModel, "claude-") {
		usedClaude = labelBoolTrue
	}

	usedNonGemini := labelBoolFalse
	if lowerModel != "" && !strings.HasPrefix(lowerModel, "gemini-") {
		usedNonGemini = labelBoolTrue
	}

	return &CodeAssistLabels{
		CascadeID:              "",
		RootCascadeID:          "",
		TrajectoryID:           "",
		LastExecutionID:        normalizedExecID,
		LastStepIndex:          "",
		RequestID:              "",
		ModelEnum:              strings.TrimSpace(modelEnum),
		TrajectorySource:       identity.TrajectorySource,
		UsedClaude:             usedClaude,
		UsedClaudeConservative: usedClaude,
		UsedNonGeminiModel:     usedNonGemini,
	}
}

func (p *Provider) authorization(ctx context.Context) (string, string, error) {
	if manager, ok := p.auth.(*AuthManager); ok {
		return manager.tokenForProject(ctx)
	}

	token, err := p.auth.Token(ctx)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.token_unavailable", "provider", p.ID())

		return "", "", fmt.Errorf("get Antigravity access token: %w", err)
	}

	digest := sha256.Sum256([]byte(token))

	return token, hex.EncodeToString(digest[:]), nil
}
