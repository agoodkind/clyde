package antigravity

import (
	"cmp"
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

	"goodkind.io/clyde/internal/adapter/openai"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/quota"
	"goodkind.io/clyde/internal/adapter/replay"
	"goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/adapter/retry"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/clydeingress"
	"goodkind.io/clyde/internal/livetrack"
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
	replies            replay.Store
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
	experiments        *experimentCache
	keepAlives         *keepAliveManager
	lifecycle          userInfoCache
	aicodeBaseURL      string
	systemPromptPrefix string
	toolNameMap        map[string]string
	lastGenerationAt   atomic.Int64
}

var _ provider.Provider = (*Provider)(nil)

// ProviderOption configures an optional Antigravity dependency.
type ProviderOption struct {
	replies replay.Store
	capture *capture.Store
	group   *livetrack.Group
}

// WithCaptureStore enables generation HTTP capture when the store records.
//
// Capture redacts credentials before writing an exchange to the store.
//
// Results:
//   - option: attaches the capture store to the Antigravity HTTP client.
func WithCaptureStore(store *capture.Store) ProviderOption {
	return ProviderOption{capture: store, group: nil, replies: replay.Store{Path: ""}}
}

// WithKeepAlives binds prompt cache timers to the adapter lifecycle.
//
// The group cancels active pings before the adapter drains its requests.
//
// Results:
//   - option: enables provider-controlled keepalives until shutdown.
func WithKeepAlives(group *livetrack.Group) ProviderOption {
	return ProviderOption{capture: nil, group: group, replies: replay.Store{Path: ""}}
}

// WithReplies enables lookup of the step that produced a child reply.
//
// The adapter shares its existing replay database across daemon generations.
//
// Results:
//   - A provider option selects the supplied store.
func WithReplies(store replay.Store) ProviderOption {
	return ProviderOption{capture: nil, group: nil, replies: store}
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
	var keepAlives *keepAliveManager
	var replies replay.Store

	for _, option := range options {
		if option.replies.Path != "" {
			replies = option.replies
		}

		if option.capture != nil {
			captureStore = option.capture
		}

		if option.group != nil {
			keepAlives = newKeepAliveManager(option.group)
		}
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
		replies:           replies,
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
		experiments:       new(experimentCache),
		keepAlives:        keepAlives,
		lifecycle: userInfoCache{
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
	order := p.keepAlives.turnOrder()

	body, toolMapper, syntheticWebSearch, err := p.prepareRequestBody(ctx, request)
	if err != nil {
		return result, err
	}

	p.lastGenerationAt.Store(p.now().UnixNano())

	credentials, err := p.authorize(ctx)
	if err != nil {
		return result, err
	}

	token, fingerprint := credentials.token, credentials.fingerprint

	project, err := p.generationProject(ctx, token, fingerprint)
	if err != nil {
		return result, err
	}

	conversationID := strings.TrimSpace(request.Cursor.ConversationID)
	if conversationID == "" {
		conversationID = clydeingress.ChatKey(request.Correlation)
	}

	turn := p.keepAlives.begin(
		keepAliveChat(conversationID, request),
		credentials.login,
		p.loginProfile(ctx),
		order,
	)
	if turn != nil {
		defer turn.finish()
	}

	conversationID = cmp.Or(conversationID, request.RequestID)

	headers, identity, err := p.streamOutboundHeaders(ctx, project)
	if err != nil {
		return result, err
	}

	envelopeConversationID, trajectoryID, sessionID := generationIdentity(conversationID, identity)

	p.ensureSessionStartup(ctx, identity, token, fingerprint)
	p.ensureTrajectoryACLs(ctx, identity, token, fingerprint, trajectoryID)
	modelEnum := p.resolveModelEnum(ctx, identity, request.Model, token, fingerprint)

	if err := p.resolveDeveloperInstructions(
		ctx,
		token,
		fingerprint,
		request.Model,
		&body,
	); err != nil {
		return result, err
	}

	applyUserRequestWrappers(&body, p.systemPromptPrefix)

	metadata := p.buildEnvelopeMetadata(
		&request,
		project,
		envelopeConversationID,
		sessionID,
		trajectoryID,
		body.Contents,
		identity,
		modelEnum,
	)
	envelope, err := NewCodeAssistEnvelope(body, metadata)
	if err != nil {
		return result, err
	}

	if turn != nil {
		turn.prepare(ctx, p, envelope, credentials, identity)
	}

	return p.executePreparedGeneration(
		ctx,
		token,
		envelope,
		headers,
		turn,
		toolMapper,
		writer,
		metadata,
		syntheticWebSearch,
		request.OpenAI,
	)
}

func (p *Provider) prepareRequestBody(
	ctx context.Context,
	request resolver.ResolvedRequest,
) (GenerateContentRequest, toolNameMapper, string, error) {
	body, syntheticWebSearch, err := buildGenerateContent(ctx, request, p.includeThoughts)
	if err != nil {
		return GenerateContentRequest{}, toolNameMapper{}, "", err
	}

	toolMapper, err := buildToolNameMapper(p.toolNameMap, body)
	if err != nil {
		return GenerateContentRequest{}, toolNameMapper{}, "", err
	}

	toolMapper.applyToRequest(&body)
	applySystemPromptPrefix(&body, p.systemPromptPrefix)

	return body, toolMapper, syntheticWebSearch, nil
}

func (p *Provider) executePreparedGeneration(
	ctx context.Context,
	token string,
	envelope CodeAssistEnvelope,
	headers http.Header,
	turn *keepAliveTurn,
	toolMapper toolNameMapper,
	writer provider.EventWriter,
	metadata EnvelopeMetadata,
	syntheticWebSearch string,
	openAIReq openai.ChatRequest,
) (provider.Result, error) {
	effectiveWriter := writer
	var serialLimiter *serialToolLimiter
	if openAIReq.ParallelTools != nil && !*openAIReq.ParallelTools && writer != nil {
		serialLimiter = newSerialToolLimiter(writer)
		effectiveWriter = serialLimiter
	}

	var execResult provider.Result
	var err error
	if syntheticWebSearch != "" {
		execResult, err = p.readPreparedGenerationWithWebSearch(
			ctx,
			token,
			envelope,
			headers,
			turn,
			toolMapper,
			effectiveWriter,
			metadata,
			syntheticWebSearch,
			openAIReq.WebSearch,
		)
	} else {
		execResult, err = p.readPreparedGeneration(
			ctx,
			token,
			envelope,
			headers,
			turn,
			toolMapper,
			effectiveWriter,
			metadata,
		)
	}

	if serialLimiter != nil {
		serialLimiter.clampResult(&execResult)
	}

	return execResult, err
}

func (p *Provider) readPreparedGeneration(
	ctx context.Context,
	token string,
	envelope CodeAssistEnvelope,
	headers http.Header,
	turn *keepAliveTurn,
	toolMapper toolNameMapper,
	writer provider.EventWriter,
	metadata EnvelopeMetadata,
) (provider.Result, error) {
	prepared, err := p.prepareGeneration(ctx, token, envelope, headers, metadata)
	if err != nil {
		return provider.Result{}, err
	}

	streamWriter := writer
	if tracked := p.trackDeliveries(ctx, &envelope, writer); tracked != nil {
		streamWriter = tracked
	}

	if toolMapper.active() && writer != nil {
		streamWriter = toolMapper.newEventWriter(streamWriter)
	}

	streamResult, err := p.executeStream(ctx, prepared, streamWriter, turn)
	toolMapper.restoreResult(&streamResult)

	return streamResult, err
}

func (p *Provider) generationProject(
	ctx context.Context,
	token string,
	fingerprint string,
) (string, error) {
	return p.projects.Project(
		ctx,
		Credential{
			AccessToken:  token,
			RefreshToken: "",
			ExpiresAt:    time.Time{},
			Fingerprint:  fingerprint,
			LoginID:      "",
		},
	)
}

func (p *Provider) executeStream(
	ctx context.Context,
	prepared *preparedStream,
	writer provider.EventWriter,
	turn *keepAliveTurn,
) (provider.Result, error) {
	for attempt := 0; ; attempt++ {
		result, committed, err := p.runGeneration(ctx, prepared, writer, turn)
		if committed || err == nil {
			return result, err
		}

		var upstream *UpstreamError
		if !errors.As(err, &upstream) {
			return result, err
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

			return result, err
		}

		delay, shouldRetry := streamRetryDelay(attempt, upstream)
		if !shouldRetry {
			return result, err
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

			return result, fmt.Errorf("wait for Antigravity stream retry: %w", sleepErr)
		}
	}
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

func (p *Provider) buildEnvelopeMetadata(
	request *resolver.ResolvedRequest,
	project string,
	conversationID string,
	sessionID string,
	trajectoryID string,
	contents []content,
	identity WireIdentity,
	modelEnum string,
) EnvelopeMetadata {
	labels := buildLabelsFromIdentity(identity, request.Model, modelEnum)
	if labels != nil && request.Agents.ParentConversation != "" {
		labels.ParentCascadeID = cliUUID(request.Agents.ParentConversation)
		labels.RootCascadeID = cliUUID(request.Agents.RootConversation)
		labels.SubagentType = "self"
	}

	return EnvelopeMetadata{
		Model:          request.Model,
		Project:        project,
		ConversationID: conversationID,
		SessionID:      sessionID,
		UnixMillis:     p.now().UnixMilli(),
		UUID:           trajectoryID,
		Step:           len(contents),
		Turn:           countModelTurns(contents),
		Execution:      countUserExecutions(contents),
		Labels:         labels,
	}
}

func isToolResponseContent(entry content) bool {
	for _, item := range entry.Parts {
		if item.FunctionResponse != nil {
			return true
		}
	}

	return false
}

func countModelTurns(contents []content) int {
	turns := 0

	for _, entry := range contents {
		if entry.Role == roleModel && !isToolResponseContent(entry) {
			turns++
		}
	}

	return turns
}

func countUserExecutions(contents []content) int {
	executions := 0
	inUserRun := false

	for _, entry := range contents {
		if entry.Role == roleUser && !isSystemMessageContent(entry) {
			if !inUserRun {
				executions++
				inUserRun = true
			}

			continue
		}

		inUserRun = false
	}

	return executions
}

func buildLabelsFromIdentity(
	identity WireIdentity,
	model string,
	modelEnum string,
) *CodeAssistLabels {
	if !identity.HasRequestLabels {
		return nil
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
		ParentCascadeID:        "",
		InboundEdges:           "",
		SubagentType:           "",
		TrajectoryID:           "",
		LastExecutionID:        "",
		LastStepIndex:          "",
		RequestID:              "",
		ModelEnum:              strings.TrimSpace(modelEnum),
		TrajectorySource:       identity.TrajectorySource,
		UsedClaude:             usedClaude,
		UsedClaudeConservative: usedClaude,
		UsedNonGeminiModel:     usedNonGemini,
		PromptCacheKeepAlive:   "",
	}
}

func (p *Provider) loginProfile(ctx context.Context) authprofile.ProfileID {
	if scoped, ok := p.auth.(*authprofile.ScopedAuth); ok {
		profile, err := scoped.Profile(ctx)
		if err != nil {
			return ""
		}

		return profile
	}

	return authprofile.DefaultProfile
}

func (p *Provider) authorization(ctx context.Context) (string, string, error) {
	credentials, err := p.authorize(ctx)

	return credentials.token, credentials.fingerprint, err
}

type authorizedLogin struct {
	token       string
	fingerprint string
	login       string
}

func (p *Provider) authorize(ctx context.Context) (authorizedLogin, error) {
	if manager, ok := p.auth.(*AuthManager); ok {
		return manager.authorize(ctx)
	}

	if source, ok := p.auth.(authprofile.AccountTokenSource); ok {
		token, login, err := source.AccountToken(ctx)
		if err == nil {
			return authorizedLogin{
				token:       token,
				fingerprint: accessTokenFingerprint(token),
				login:       login,
			}, nil
		}

		if !errors.Is(err, authprofile.ErrAccountIDUnavailable) {
			slog.WarnContext(ctx, "adapter.antigravity.token_unavailable", "provider", p.ID())

			return authorizedLogin{}, fmt.Errorf("get Antigravity account credentials: %w", err)
		}
	}

	token, err := p.auth.Token(ctx)
	if err != nil {
		slog.WarnContext(ctx, "adapter.antigravity.token_unavailable", "provider", p.ID())

		return authorizedLogin{}, fmt.Errorf("get Antigravity access token: %w", err)
	}

	fingerprint := accessTokenFingerprint(token)

	return authorizedLogin{token: token, fingerprint: fingerprint, login: fingerprint}, nil
}

func accessTokenFingerprint(token string) string {
	digest := sha256.Sum256([]byte(token))

	return hex.EncodeToString(digest[:])
}
