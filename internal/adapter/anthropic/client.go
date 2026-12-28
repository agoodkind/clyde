package anthropic

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"goodkind.io/clyde/internal/adapter/wireflags"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/clock"
	"goodkind.io/clyde/internal/mitm/capture"
)

// sessionID is a per-daemon-process UUIDv4 used for the session
// correlation header. Generated lazily once at the first messages
// request and stable for the lifetime of the daemon.
var sessionID = onceSessionID()

func onceSessionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure on macOS is effectively impossible.
		// Fall back to a stable string so the header is always set.
		return "00000000-0000-4000-8000-000000000000"
	}

	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)

	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// New builds a Client. If httpClient is nil a 10 minute timeout
// client is used; long timeouts matter because /v1/messages can keep
// a connection open for the full inference window on large outputs.
// cfg carries wire values from [adapter.client_identity] and
// [adapter.anthropic.oauth]. source supplies the bearer token per request. A
// nil source is tolerated at construction but every request then fails with a
// missing oauth source error. New does not validate cfg; callers should refuse
// to start when required fields are empty.
func New(httpClient *http.Client, source OAuthSource, cfg Config) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Minute}
	}

	return &Client{
		http:            httpClient,
		oauth:           source,
		cfg:             cfg,
		flavorLoader:    newWireFlavorsLoader(),
		modelLines:      atomic.Pointer[map[string]string]{},
		rejectedBetasMu: sync.RWMutex{},
		rejectedBetas:   nil,
		omittedFields:   nil,
	}
}

// SystemPromptPrefix returns the configured prefix so callers
// (oauth_handler) can prepend it to outgoing system prompts without
// reaching into the Client struct.
func (c *Client) SystemPromptPrefix() string { return c.cfg.SystemPromptPrefix }

// MessagesURL returns the upstream URL for /v1/messages requests. Used
// by the adapter dispatch layer to populate egress session metadata.
func (c *Client) MessagesURL() string { return c.cfg.MessagesURL }

// UserAgent returns the configured User-Agent so callers can derive
// a semver-like prefix for the billing line without re-parsing config.
func (c *Client) UserAgent() string { return c.cfg.UserAgent }

// CCVersion returns the configured cc_version fallback when User-Agent
// parsing yields no version segment.
func (c *Client) CCVersion() string { return c.cfg.CCVersion }

// CCEntrypoint returns the configured cc_entrypoint suffix for the
// billing line.
func (c *Client) CCEntrypoint() string { return c.cfg.CCEntrypoint }

// AccountID returns the Anthropic account UUID for the request's active login
// profile when the configured OAuth source implements AccountIDSource.
func (c *Client) AccountID(ctx context.Context) (string, error) {
	if c == nil || c.oauth == nil {
		return "", nil
	}

	source, ok := c.oauth.(authprofile.AccountIDSource)
	if !ok {
		return "", nil
	}

	accountID, err := source.AccountID(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"anthropic.identity.account_id_failed",
			"concern",
			"adapter.providers.anthropic.oauth",
			"subcomponent",
			"anthropic",
			"err",
			err.Error(),
		)

		return "", fmt.Errorf("anthropic account ID: %w", err)
	}

	return accountID, nil
}

// StreamEvents issues a streaming /v1/messages request and invokes sink
// for each decoded stream event (text, tool-use lifecycle, thinking,
// and final stop).
func (c *Client) StreamEvents(
	ctx context.Context,
	req Request,
	sink EventSink,
) (Usage, string, error) {
	log := anthropicRequestLog.Logger()
	req.Stream = true
	resp, err := c.do(ctx, req)
	if err != nil {
		return Usage{}, "", err
	}

	defer func() { _ = resp.Body.Close() }()

	usage := Usage{
		InputTokens:              0,
		OutputTokens:             0,
		CacheCreationInputTokens: 0,
		CacheReadInputTokens:     0,
		CacheCountsReported:      false,
		ThinkingTokens:           nil,
	}
	stopReason := ""
	blockTypes := make(map[int]string)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 1<<20), 8<<20)

	var currentEvent string

	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event:"):
			currentEvent = strings.TrimSpace(line[len("event:"):])
		case strings.HasPrefix(line, "data:"):
			data := strings.TrimSpace(line[len("data:"):])
			if data == "" {
				continue
			}

			if err := dispatchSSE(
				currentEvent,
				data,
				sink,
				&usage,
				&stopReason,
				blockTypes,
			); err != nil {
				return usage, stopReason, err
			}
		}
	}

	if err := scanner.Err(); err != nil {
		log.WarnContext(
			ctx,
			"anthropic.stream.scan_failed",
			"concern",
			"adapter.providers.anthropic.sse",
			"subcomponent",
			"anthropic",
			"model",
			req.Model,
			"err",
			err.Error(),
		)

		return usage, stopReason, fmt.Errorf("anthropic stream scan: %w", err)
	}

	return usage, stopReason, nil
}

// Do executes a native `/v1/messages` request and returns the decoded
// upstream HTTP response for callers that need to preserve Anthropic JSON
// or SSE framing at the adapter boundary.
func (c *Client) Do(ctx context.Context, req Request) (*http.Response, error) {
	return c.doWithOptions(ctx, req, true)
}

const (
	countTokensDefaultTimeout     = 30 * time.Second
	countTokensMaxErrorBodyBytes  = 4096
	countTokensMaxErrorMessageLen = 600
)

var (
	errMissingOAuthSource      = errors.New("anthropic client missing oauth source")
	errMessagesURLUnconfigured = errors.New("anthropic messages endpoint is not configured")
)

type countTokensModelEnvelope struct {
	Model string `json:"model"`
}

type countTokensHeaders struct {
	anthropicVersion string
	anthropicBeta    string
	userAgent        string
}

// CountTokens posts body to Anthropic's /v1/messages/count_tokens?beta=true
// endpoint using OAuth bearer authentication. On HTTP 401 it attempts a single
// token refresh via recoverTokenAfter401 and retries once.
func (c *Client) CountTokens(ctx context.Context, body []byte) (int, int, error) {
	log := anthropicRequestLog.Logger()
	if c == nil || c.oauth == nil {
		return 0, 0, errMissingOAuthSource
	}

	targetURL, err := c.countTokensURL(ctx)
	if err != nil {
		return 0, 0, err
	}

	model := extractCountTokensModel(body)
	headers, flavor := c.resolveCountTokensHeaders(ctx, model)

	token, err := c.oauth.Token(ctx)
	if err != nil {
		log.WarnContext(
			ctx,
			"anthropic.count_tokens.auth_lookup_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"model",
			model,
			"err",
			err.Error(),
		)

		return 0, 0, fmt.Errorf("oauth token: %w", err)
	}

	inputTokens, status, err := c.doCountTokensRequest(ctx, targetURL, body, token, headers)
	if status == http.StatusUnauthorized {
		if freshToken := c.recoverTokenAfter401(ctx, model, token); freshToken != "" {
			token = freshToken
			inputTokens, status, err = c.doCountTokensRequest(ctx, targetURL, body, token, headers)
		}
	}

	if status == http.StatusBadRequest && err != nil {
		if rejected := parseRejectedBetaFlags([]byte(err.Error())); len(rejected) > 0 {
			if filtered, removed := wireflags.Suppress(headers.anthropicBeta, rejected); len(
				removed,
			) > 0 {
				c.recordRejectedBetaFlags(ctx, model, flavor, removed, err.Error())
				log.WarnContext(
					ctx,
					"anthropic.wire.self_healed",
					"concern",
					"adapter.providers.anthropic.request",
					"subcomponent",
					"anthropic",
					"model",
					model,
					"flavor_slug",
					flavor.Slug,
					"kind",
					string(capture.WireHealStripBeta),
					"targets",
					removed,
				)
				headers.anthropicBeta = filtered
				inputTokens, status, err = c.doCountTokensRequest(
					ctx,
					targetURL,
					body,
					token,
					headers,
				)
			}
		}
	}

	return inputTokens, status, err
}

func (c *Client) countTokensURL(ctx context.Context) (string, error) {
	messagesURL := strings.TrimSpace(c.cfg.MessagesURL)
	if messagesURL == "" {
		return "", errMessagesURLUnconfigured
	}

	parsed, err := url.Parse(messagesURL)
	if err != nil {
		log := anthropicRequestLog.Logger()
		log.WarnContext(
			ctx,
			"anthropic.count_tokens.url_parse_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"err",
			err.Error(),
		)

		return "", fmt.Errorf("parse anthropic messages URL: %w", err)
	}

	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/count_tokens"
	query := parsed.Query()
	query.Set("beta", "true")
	parsed.RawQuery = query.Encode()

	return parsed.String(), nil
}

func extractCountTokensModel(body []byte) string {
	var envelope countTokensModelEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ""
	}

	return strings.TrimSpace(envelope.Model)
}

func (c *Client) resolveCountTokensHeaders(
	ctx context.Context,
	model string,
) (countTokensHeaders, WireFlavor) {
	headers := countTokensHeaders{
		anthropicVersion: strings.TrimSpace(c.cfg.OAuthAnthropicVersion),
		anthropicBeta:    strings.TrimSpace(c.cfg.BetaHeader),
		userAgent:        strings.TrimSpace(c.cfg.UserAgent),
	}

	headers, flavor := c.applyFlavorCountTokensHeaders(ctx, model, headers)

	if headers.anthropicBeta != "" {
		effectiveFlavor := flavor
		if strings.TrimSpace(effectiveFlavor.AnthropicBeta) == "" {
			effectiveFlavor.AnthropicBeta = headers.anthropicBeta
		}

		filtered, _ := wireflags.Suppress(
			headers.anthropicBeta,
			c.effectiveStripWireFlagsForRequest(ctx, model, effectiveFlavor, false),
		)
		headers.anthropicBeta = filtered
	}

	return headers, flavor
}

func (c *Client) applyFlavorCountTokensHeaders(
	ctx context.Context,
	model string,
	headers countTokensHeaders,
) (countTokensHeaders, WireFlavor) {
	var zero WireFlavor
	if model == "" {
		return headers, zero
	}

	flavor, err := c.activeFlavor(
		ctx,
		WireFlavorFeatureVector{
			ModelID:              model,
			WireProfile:          "",
			RequestClass:         "",
			IsThreadContinuation: false,
			HasTools:             false,
			HasThinking:          false,
			HasStructuredOutput:  false,
			IsSubagent:           false,
		},
	)
	if err != nil {
		return headers, zero
	}

	if version := strings.TrimSpace(flavor.AnthropicVersion); version != "" {
		headers.anthropicVersion = version
	}

	if beta := strings.TrimSpace(flavor.AnthropicBeta); beta != "" {
		headers.anthropicBeta = beta
	}

	headers.userAgent = preferNewerUserAgent(flavor.UserAgent, headers.userAgent)

	return headers, flavor
}

func (c *Client) doCountTokensRequest(
	ctx context.Context,
	targetURL string,
	body []byte,
	token string,
	headers countTokensHeaders,
) (int, int, error) {
	log := anthropicRequestLog.Logger()
	httpReq, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		targetURL,
		bytes.NewReader(body),
	)
	if err != nil {
		log.WarnContext(
			ctx,
			"anthropic.count_tokens.request_build_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"err",
			err.Error(),
		)

		return 0, 0, fmt.Errorf("build count_tokens request: %w", err)
	}

	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if headers.anthropicVersion != "" {
		httpReq.Header.Set("Anthropic-Version", headers.anthropicVersion)
	}

	if headers.anthropicBeta != "" {
		httpReq.Header.Set("Anthropic-Beta", headers.anthropicBeta)
	}

	if headers.userAgent != "" {
		httpReq.Header.Set("User-Agent", headers.userAgent)
	}

	httpClient := c.http
	if httpClient == nil {
		httpClient = &http.Client{Timeout: countTokensDefaultTimeout}
	}

	resp, doErr := httpClient.Do(httpReq)
	if doErr != nil {
		return 0, http.StatusBadGateway, &UpstreamError{
			Classification:  Classify(nil, doErr),
			OriginalMessage: "",
			RetryAfter:      "",
			Status:          0,
			Message:         fmt.Sprintf("post /v1/messages/count_tokens: %v", doErr),
			Cause:           doErr,
			ErrorType:       ErrorKindNone,
		}
	}

	decodeResponseBody(resp)
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, countTokensMaxErrorBodyBytes))
		msg := truncate(string(errBody), countTokensMaxErrorMessageLen)

		return 0, resp.StatusCode, &UpstreamError{
			Classification:  Classify(resp, nil),
			OriginalMessage: msg,
			RetryAfter:      resp.Header.Get("Retry-After"),
			Status:          resp.StatusCode,
			Message:         msg,
			Cause:           nil,
			ErrorType:       ErrorKindNone,
		}
	}

	var decoded CountTokensResponse
	if decodeErr := json.NewDecoder(resp.Body).Decode(&decoded); decodeErr != nil {
		log.WarnContext(
			ctx,
			"anthropic.count_tokens.decode_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"status",
			resp.StatusCode,
			"err",
			decodeErr.Error(),
		)

		return 0, resp.StatusCode, fmt.Errorf("count_tokens: decode response: %w", decodeErr)
	}

	return decoded.InputTokens, resp.StatusCode, nil
}

func (c *Client) do(ctx context.Context, req Request) (*http.Response, error) {
	return c.doWithOptions(ctx, req, false)
}

func (c *Client) doWithOptions(
	ctx context.Context,
	req Request,
	nativeIngress bool,
) (*http.Response, error) {
	log := anthropicRequestLog.Logger()
	if c.oauth == nil {
		return nil, errors.New("anthropic client missing oauth source")
	}

	if req.MaxTokens <= 0 {
		req.MaxTokens = MaxOutputTokens
	}

	flavor, body, err := c.prepareRequestBody(ctx, &req, nativeIngress)
	if err != nil {
		return nil, err
	}

	token, err := c.oauth.Token(ctx)
	if err != nil {
		log.WarnContext(
			ctx,
			"anthropic.messages.auth_lookup_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"model",
			req.Model,
			"err",
			err.Error(),
		)

		return nil, fmt.Errorf("oauth token: %w", err)
	}

	httpReq, err := c.buildMessagesRequest(ctx, req, body, token, flavor, 0)
	if err != nil {
		return nil, err
	}

	c.checkMessagesWireParity(ctx, req, httpReq.Header, body, flavor)

	postStarted := clock.Now()
	ex := egressExchange{
		method:     httpReq.Method,
		host:       httpReq.URL.Host,
		path:       httpReq.URL.Path,
		reqType:    httpReq.Header.Get("Content-Type"),
		reqHeaders: httpReq.Header,
		reqBody:    body,
		started:    postStarted,
	}
	resp, err := c.http.Do(httpReq)
	if resp != nil {
		// We set Accept-Encoding explicitly, so Go's transparent gzip
		// handling is disabled.
		// Swap resp.Body in place with a decoding reader so every
		// downstream consumer (error body readers, SSE stream parser)
		// sees plaintext. Unsupported encodings (br, zstd) leave the
		// body untouched so callers can still inspect bytes for debug.
		decodeResponseBody(resp)
	}

	if err != nil {
		return nil, postFailedError(ctx, req.Model, len(body), postStarted, err)
	}

	resp, postStarted = c.retryMessages(ctx, req, body, flavor, resp, httpReq, postStarted)

	base := responseEvent{
		Subcomponent:  "anthropic",
		Model:         req.Model,
		Status:        resp.StatusCode,
		RequestID:     resp.Header.Get("Request-Id"),
		RequestBytes:  len(body),
		ResponseBytes: 0,
		DurationMs:    clock.Since(postStarted).Milliseconds(),
		RateLimits:    rateLimitAttrs(resp.Header),
		RetryAfter:    "",
		Err:           "",
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, c.handle429Response(ctx, req, resp, base, ex)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, c.upstreamStatusError(ctx, resp, base, ex)
	}

	logResponse(ctx, slog.LevelDebug, "anthropic.messages.connected", base)
	if req.OnHeaders != nil {
		req.OnHeaders(resp.Header.Clone())
	}

	c.attachEgressObservers(ctx, resp, base, ex)

	return resp, nil
}

func postFailedError(
	ctx context.Context,
	model string,
	requestBytes int,
	postStarted time.Time,
	err error,
) error {
	logResponse(
		ctx,
		slog.LevelError,
		"anthropic.messages.post_failed",
		responseEvent{
			Subcomponent:  "anthropic",
			Model:         model,
			Status:        0,
			RequestID:     "",
			RequestBytes:  requestBytes,
			ResponseBytes: 0,
			DurationMs:    clock.Since(postStarted).Milliseconds(),
			RateLimits:    nil,
			RetryAfter:    "",
			Err:           err.Error(),
		},
	)

	return &UpstreamError{
		Classification:  Classify(nil, err),
		OriginalMessage: "",
		RetryAfter:      "",
		Status:          0,
		Message:         fmt.Sprintf("post /v1/messages: %v", err),
		Cause:           err,
		ErrorType:       ErrorKindNone,
	}
}

func (c *Client) upstreamStatusError(
	ctx context.Context,
	resp *http.Response,
	base responseEvent,
	ex egressExchange,
) error {
	errBody := readDecodedBody(resp)
	ev := base
	// The capture store saves the error body when one is configured. The log
	// records only the byte count, and the UpstreamError message returns the
	// truncated body to the client.
	ev.ResponseBytes = len(errBody)
	logResponse(ctx, slog.LevelError, "anthropic.messages.upstream_error", ev)
	c.recordEgress(ctx, ex, resp.StatusCode, resp.Header, errBody)

	return &UpstreamError{
		Classification:  Classify(resp, nil),
		OriginalMessage: truncate(string(errBody), 600),
		RetryAfter:      resp.Header.Get("Retry-After"),
		Status:          resp.StatusCode,
		Message:         truncate(string(errBody), 600),
		Cause:           nil,
		ErrorType:       ErrorKindNone,
	}
}

// handle429Response builds the typed UpstreamError for a 429 reply, logs the
// rate-limit event, and fires the OnHeaders callback. The returned error is
// the value do() propagates to its caller.
func (c *Client) handle429Response(
	ctx context.Context,
	req Request,
	resp *http.Response,
	base responseEvent,
	ex egressExchange,
) error {
	errBody := readDecodedBody(resp)
	ev := base
	ev.RetryAfter = resp.Header.Get("Retry-After")
	// The error body is persisted to the capture store when one is configured,
	// never to the log; the JSONL leg keeps only the byte count. The body still
	// reaches the client through the rate-limit message built below. ResponseBytes
	// records the upstream error-body size.
	ev.ResponseBytes = len(errBody)
	logResponse(ctx, slog.LevelWarn, "anthropic.ratelimit", ev)
	c.recordEgress(ctx, ex, resp.StatusCode, resp.Header, errBody)

	// Surface unified rate-limit headers to the OnHeaders callback even
	// on 429 so the chat handler can Claim and inject the in-band
	// overage / early-warning notice into the user-facing error. The
	// 200-OK path also calls OnHeaders; this is the rejection peer of
	// that hook and is intentionally invoked before returning.
	if req.OnHeaders != nil {
		slog.LogAttrs(
			ctx,
			slog.LevelDebug,
			"anthropic.notice.headers_observed",
			slog.String("concern", "adapter.notice"),
			slog.String("subcomponent", "anthropic"),
			slog.String("phase", "ratelimit_429"),
			slog.String("model", req.Model),
			slog.String("request_id", resp.Header.Get("Request-Id")),
		)
		req.OnHeaders(resp.Header.Clone())
	}

	class := Classify(resp, nil)
	var message string
	switch {
	case FormatRateLimitMessage(resp.Header) != "":
		message = FormatRateLimitMessage(resp.Header)
	case strings.Contains(string(errBody), "Extra usage is required for long context"):
		message = "Extra usage is required for 1M context · enable extra usage at claude.ai/settings/usage, or switch to a standard-context model"
	default:
		message = truncate(string(errBody), 600)
	}

	return &UpstreamError{
		Classification:  class,
		OriginalMessage: truncate(string(errBody), 600),
		RetryAfter:      ev.RetryAfter,
		Status:          resp.StatusCode,
		Message:         message,
		Cause:           nil,
		ErrorType:       ErrorKindNone,
	}
}

// prepareRequestBody resolves the wire flavor and produces the marshaled
// outbound body the learned baseline shapes. It resolves the flavor
// before marshaling so the captured billing attestation can be
// substituted into the attribution block. A missing or invalid baseline
// returns the typed sentinel unchanged so the dispatch layer can map it
// to an HTTP 503 rather than sending a wrong-shaped request with no
// identity.
func (c *Client) prepareRequestBody(
	ctx context.Context,
	req *Request,
	nativeIngress bool,
) (WireFlavor, []byte, error) {
	log := anthropicRequestLog.Logger()
	flavor, err := c.activeFlavor(ctx, featureVectorForRequest(*req))
	if err != nil {
		log.WarnContext(
			ctx,
			"anthropic.messages.wire_baseline_unavailable",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"model",
			req.Model,
			"err",
			err.Error(),
		)

		return WireFlavor{}, nil, err
	}

	if nativeIngress {
		c.applyNativeOAuthShape(ctx, req, flavor)
	}

	applyBillingAttestation(req.SystemBlocks, flavor.BillingAttestation)
	c.applyWireHealingToRequest(ctx, req, flavor)

	body, err := json.Marshal(req)
	if err != nil {
		log.WarnContext(
			ctx,
			"anthropic.messages.marshal_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"model",
			req.Model,
			"err",
			err.Error(),
		)

		return WireFlavor{}, nil, fmt.Errorf("marshal anthropic request: %w", err)
	}

	return flavor, body, nil
}

// buildMessagesRequest assembles the outbound /v1/messages POST: it
// constructs the [http.Request] with the marshaled body bytes, attaches the
// bearer token, and applies every wire identity header the captured flavor
// and config dictate. The helper exists so the on-401 retry path can rebuild
// the request with a fresh token without re-marshaling the body. The flavor
// is resolved once by the caller and threaded through so the header build
// and the body shaping in do() agree on a single resolved baseline.
func (c *Client) buildMessagesRequest(
	ctx context.Context,
	req Request,
	body []byte,
	token string,
	flavor WireFlavor,
	retryCount int,
) (*http.Request, error) {
	log := anthropicRequestLog.Logger()
	httpReq, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		c.cfg.MessagesURL,
		bytes.NewReader(body),
	)
	if err != nil {
		log.WarnContext(
			ctx,
			"anthropic.messages.request_build_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"model",
			req.Model,
			"url",
			c.cfg.MessagesURL,
			"err",
			err.Error(),
		)

		return nil, fmt.Errorf("build messages request: %w", err)
	}

	dropped := c.applyMessagesHeaders(httpReq, req, token, flavor, retryCount)
	if len(dropped) > 0 {
		keys := make([]string, 0, len(dropped))
		for k := range dropped {
			keys = append(keys, k)
		}

		log.WarnContext(
			ctx,
			"anthropic.probe.headers_dropped",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"dropped",
			keys,
		)
	}

	// The request body is never logged, even at Debug: it carries the user
	// prompt. The full outbound body lives in the capture store; the log keeps
	// only the size and the redacted headers.
	log.DebugContext(
		ctx,
		"anthropic.messages.request",
		"concern",
		"adapter.providers.anthropic.request",
		"subcomponent",
		"anthropic",
		"model",
		req.Model,
		"url",
		c.cfg.MessagesURL,
		"request_bytes",
		len(body),
		"headers",
		redactedOutboundHeaders(httpReq.Header),
	)

	return httpReq, nil
}

// captureTee is the [io.ReadCloser] shim the egress capture wraps around
// resp.Body. Reads pass through unchanged; bytes also accumulate in a shared
// [capture.CappedBuffer] up to cap. On Close, onClose fires once with the
// captured slice, the truncation flag, and the total read count. Stream parsers
// downstream see a normal ReadCloser, so the lifecycle is invisible.
type captureTee struct {
	inner   io.ReadCloser
	buf     *capture.CappedBuffer
	onClose func(captured []byte, truncated bool, totalRead int)
	closed  bool
}

func newCaptureTee(
	inner io.ReadCloser,
	capBytes int,
	onClose func(captured []byte, truncated bool, totalRead int),
) *captureTee {
	return &captureTee{
		inner:   inner,
		buf:     capture.NewCappedBuffer(capBytes),
		onClose: onClose,
		closed:  false,
	}
}

// Read passes through the inner Read; bytes also accumulate (capped) in the
// shared buffer. A terminal [io.EOF] is returned bare, not wrapped, because
// the SSE consumer is a [bufio.Scanner] whose Err() compares the read error
// against [io.EOF] with == (see stdlib bufio/scan.go), so a wrapped EOF would
// be mistaken for a real failure and abort the stream scan. Genuine non-EOF
// errors are wrapped with context and emitted on the SSE concern.
func (t *captureTee) Read(p []byte) (int, error) {
	n, err := t.inner.Read(p)
	if n > 0 {
		_, _ = t.buf.Write(p[:n])
	}

	if err == nil {
		return n, nil
	}

	if errors.Is(err, io.EOF) {
		return n, io.EOF
	}

	slog.Warn(
		"anthropic.sse.tee_read_failed",
		"concern",
		"adapter.providers.anthropic.sse",
		"subcomponent",
		"anthropic",
		"err",
		err.Error(),
	)

	return n, fmt.Errorf("captureTee read: %w", err)
}

// Close closes the inner body and fires onClose exactly once with the
// captured slice, truncation flag, and total read count. Inner Close errors
// are wrapped with context for callers; the on-close emission still fires
// regardless so the captured body is always logged.
func (t *captureTee) Close() error {
	err := t.inner.Close()
	if !t.closed {
		t.closed = true
		if t.onClose != nil {
			t.onClose(t.buf.Bytes(), t.buf.Truncated(), t.buf.TotalRead())
		}
	}

	if err == nil {
		return nil
	}

	slog.Warn(
		"anthropic.wire_capture.tee_close_failed",
		"concern",
		"adapter.providers.anthropic.wire_capture",
		"subcomponent",
		"anthropic",
		"err",
		err.Error(),
	)

	return fmt.Errorf("captureTee close: %w", err)
}

// activeFlavor returns the captured wire flavor we mirror on outbound
// requests. The learned claude-cli interactive flavor is selected by
// the request feature vector captured in the baseline. The flavor is
// loaded at request time from the daemon-owned MITM baseline so
// identity drift surfaces in daemon-owned drift checks. There is no
// compiled-in fallback: a missing, invalid, or unseeded baseline error
// returns a typed sentinel-bearing error so the caller can map it to an
// HTTP 503.
func (c *Client) activeFlavor(
	ctx context.Context,
	featureVector WireFlavorFeatureVector,
) (WireFlavor, error) {
	var zero WireFlavor
	if c.flavorLoader == nil {
		c.flavorLoader = newWireFlavorsLoader()
	}

	flavors, err := c.flavorLoader.Load(ctx, c.cfg.CaptureStore)
	if err != nil {
		// The loader logs the specific cause on its concern; return the
		// typed sentinel-bearing error unchanged so the dispatch layer
		// can map it to an operator-actionable HTTP 503.
		return zero, err
	}

	selection, err := selectInteractiveFlavor(flavors, featureVector, c.currentModelLines())
	if err != nil {
		if errors.Is(err, ErrBaselineInvalid) {
			slog.WarnContext(
				ctx,
				"anthropic.wire_baseline.no_interactive_flavor",
				"concern",
				wireBaselineConcern,
				"subcomponent",
				"anthropic",
				"model",
				featureVector.ModelID,
			)
		}

		if errors.Is(err, ErrFlavorUnseeded) {
			slog.WarnContext(
				ctx,
				"anthropic.wire_baseline.flavor_unseeded",
				"concern",
				wireBaselineConcern,
				"subcomponent",
				"anthropic",
				"model",
				featureVector.ModelID,
			)
		}

		return zero, err
	}

	selection.logBorrowed(ctx, featureVector.ModelID)

	return selection.flavor, nil
}

// httpContentEncoding enumerates the Content-Encoding values the
// Anthropic client decodes inline before returning the response body
// to higher layers.
type httpContentEncoding string

const (
	httpContentEncodingGzip    httpContentEncoding = "gzip"
	httpContentEncodingDeflate httpContentEncoding = "deflate"
	httpContentEncodingBrotli  httpContentEncoding = "br"
	httpContentEncodingZstd    httpContentEncoding = "zstd"
)

type zstdReadCloser struct {
	*zstd.Decoder
}

func (z zstdReadCloser) Close() error {
	z.Decoder.Close()

	return nil
}

func decodeResponseBody(resp *http.Response) {
	enc := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if enc == "" || enc == "identity" {
		return
	}

	switch httpContentEncoding(enc) {
	case httpContentEncodingGzip:
		zr, err := gzip.NewReader(resp.Body)
		if err != nil {
			anthropicRequestLog.Logger().Warn(
				"anthropic.response.gzip_decode_failed",
				"concern",
				"adapter.providers.anthropic.request",
				"subcomponent",
				"anthropic",
				"err",
				err.Error(),
			)

			return
		}

		resp.Body = &decodedBody{r: zr, src: resp.Body}
		clearDecodedResponseHeaders(resp)
	case httpContentEncodingDeflate:
		fr := flate.NewReader(resp.Body)
		resp.Body = &decodedBody{r: fr, src: resp.Body}
		clearDecodedResponseHeaders(resp)
	case httpContentEncodingBrotli:
		br := brotli.NewReader(resp.Body)
		resp.Body = &decodedBody{r: io.NopCloser(br), src: resp.Body}
		clearDecodedResponseHeaders(resp)
	case httpContentEncodingZstd:
		zr, err := zstd.NewReader(resp.Body)
		if err != nil {
			anthropicRequestLog.Logger().Warn(
				"anthropic.response.zstd_decode_failed",
				"concern",
				"adapter.providers.anthropic.request",
				"subcomponent",
				"anthropic",
				"err",
				err.Error(),
			)

			return
		}

		resp.Body = &decodedBody{r: zstdReadCloser{Decoder: zr}, src: resp.Body}
		clearDecodedResponseHeaders(resp)
	default:
		anthropicRequestLog.Logger().Warn(
			"anthropic.response.unsupported_encoding",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"encoding",
			enc,
		)
	}
}

func clearDecodedResponseHeaders(resp *http.Response) {
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
}

// decodedBody wraps a decompressing reader so Close() also closes the
// underlying response body the http client owns.
type decodedBody struct {
	r   io.ReadCloser
	src io.ReadCloser
}

func (d *decodedBody) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	switch {
	case err == nil:
		return n, nil
	case errors.Is(err, io.EOF):
		return n, io.EOF
	default:
		return n, fmt.Errorf("read decoded anthropic body: %w", err)
	}
}

func (d *decodedBody) Close() error {
	rerr := d.r.Close()
	serr := d.src.Close()
	if rerr != nil {
		slog.Warn(
			"adapter.anthropic.decoded_body.reader_close_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"err",
			rerr,
		)

		return fmt.Errorf("close decoded anthropic reader: %w", rerr)
	}

	if serr != nil {
		slog.Warn(
			"adapter.anthropic.decoded_body.source_close_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"err",
			serr,
		)

		return fmt.Errorf("close anthropic source body: %w", serr)
	}

	return nil
}

// readDecodedBody reads resp.Body to EOF and closes it. Assumes
// decodeResponseBody already wrapped Body if Content-Encoding was set.
// Returns the bytes the caller would have seen as if no encoding was
// applied.
func readDecodedBody(resp *http.Response) []byte {
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)

	return b
}
