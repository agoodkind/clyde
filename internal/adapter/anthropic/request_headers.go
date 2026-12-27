package anthropic

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"goodkind.io/clyde/internal/adapter/wireflags"
)

// applyMessagesHeaders sets every outbound header /v1/messages requires onto
// httpReq: bearer auth, protocol version, content negotiation, the captured
// wire flavor identity headers, request metadata headers, and the optional
// CLYDE_PROBE_DROP exclusion set. The returned drop set is non-nil only when
// an operator opted into header omission for local debugging. The flavor is
// resolved by do() and passed in, so a missing or invalid baseline is rejected
// before this point and the request never goes out with no identity.
func (c *Client) applyMessagesHeaders(
	httpReq *http.Request,
	req Request,
	token string,
	flavor WireFlavor,
	retryCount int,
) map[string]struct{} {
	httpReq.Header.Set("Authorization", "Bearer "+token)
	// Prefer the learned baseline's anthropic-version; the loader
	// validates it is non-empty so the flavor wins in practice. Fall
	// back to the configured value only when the flavor carries none.
	anthropicVersion := strings.TrimSpace(flavor.AnthropicVersion)
	if anthropicVersion == "" {
		anthropicVersion = c.cfg.OAuthAnthropicVersion
	}

	httpReq.Header.Set("Anthropic-Version", anthropicVersion)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if req.Stream {
		// Keep SSE uncompressed. Compressed streaming responses can
		// coalesce small tool argument deltas inside the upstream
		// compressor/decompressor even when our downstream SSE writer
		// flushes every chunk.
		httpReq.Header.Set("Accept-Encoding", "identity")
	} else {
		httpReq.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	}

	dropped := probeDropSet()
	setHard := func(key, value string) {
		if _, skip := dropped[strings.ToLower(key)]; skip {
			return
		}

		httpReq.Header.Set(key, value)
	}

	beta := flavor.AnthropicBeta
	filtered, removed := wireflags.Suppress(
		beta,
		c.effectiveStripWireFlagsForRequest(
			httpReq.Context(),
			req.Model,
			flavor,
			len(req.Safeguards) > 0,
		),
	)
	if len(removed) > 0 {
		anthropicRequestLog.Logger().DebugContext(
			httpReq.Context(),
			"anthropic.messages.wire_flags_stripped",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"model",
			req.Model,
			"removed",
			removed,
		)
		beta = filtered
	}

	setHard("Anthropic-Beta", beta)
	setHard("User-Agent", preferNewerUserAgent(flavor.UserAgent, c.cfg.UserAgent))

	for _, h := range freeIdentityHeaders(c, flavor) {
		httpReq.Header.Set(h.key, h.value)
	}

	applyRequestMetadataHeaders(setHard, req, retryCount)

	return dropped
}

func applyRequestMetadataHeaders(
	setHeader func(key, value string),
	req Request,
	retryCount int,
) {
	if retryCount < 0 {
		retryCount = 0
	}

	clientRequestID := ""
	if req.RequestHeaders != nil {
		clientRequestID = strings.TrimSpace(req.RequestHeaders.ClientRequestID)
	}

	if clientRequestID == "" {
		clientRequestID = uuid.NewString()
	}

	setHeader("X-Client-Request-Id", clientRequestID)
	setHeader("X-Stainless-Retry-Count", strconv.Itoa(retryCount))

	if req.RequestHeaders == nil {
		return
	}

	meta := req.RequestHeaders
	setIfPresent := func(key, value string) {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			setHeader(key, trimmed)
		}
	}

	setIfPresent("X-Claude-Code-Prompt-Id", meta.PromptID)
	setIfPresent("X-Claude-Code-Request-Class", meta.RequestClass)
	setIfPresent("X-Claude-1p-Request-Class", meta.FirstPartyRequestClass)
	if req.Stream {
		setIfPresent("Anthropic-Dispatch-Id", meta.DispatchID)
	}

	if req.Thread != nil && strings.TrimSpace(req.Thread.PreviousMessageID) != "" {
		setIfPresent("Anthropic-Routing-Hint", meta.RoutingHint)
	}

	setIfPresent("Anthropic-Usage-Limit", meta.UsageLimit)
	setIfPresent("X-Claude-Code-Agent-Id", meta.AgentID)
	setIfPresent("X-Claude-Code-Agent-Type", meta.AgentType)
	setIfPresent("X-Claude-Code-Parent-Agent-Id", meta.ParentAgentID)
	if requestHasToolResult(req) {
		setIfPresent("X-Claude-Code-Prev-Tool-Durations", meta.PrevToolDurations)
	}

	if compaction := strings.TrimSpace(meta.Compaction); compaction != "" {
		setHeader("X-Claude-Code-Compaction", compaction)
		setHeader("X-Cc-Compaction-Request", compaction)
	}

	if contextCompacted := strings.TrimSpace(meta.ContextCompacted); contextCompacted != "" {
		setHeader("X-Claude-Code-Context-Compacted", contextCompacted)
		setHeader("X-Cc-Context-Compacted", contextCompacted)
	}
}

func requestHasToolResult(req Request) bool {
	for _, msg := range req.Messages {
		for _, block := range msg.Content {
			if block.Type == "tool_result" {
				return true
			}
		}
	}

	return false
}

// probeDropSet returns the lowercased set of header names in CLYDE_PROBE_DROP.
func probeDropSet() map[string]struct{} {
	raw := strings.TrimSpace(os.Getenv("CLYDE_PROBE_DROP"))
	if raw == "" {
		return nil
	}

	out := map[string]struct{}{}

	for part := range strings.SplitSeq(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if name != "" {
			out[name] = struct{}{}
		}
	}

	return out
}

type freeHeader struct {
	key   string
	value string
}

// freeIdentityHeaders returns the per-request identity headers that
// are not auth or cache-control. Static values come from the resolved
// WireFlavor; runtime-only fields (per-process session id, timeout
// derived from c.http.Timeout) override the captured value.
//
// For versioned SDK headers (X-Stainless-Package-Version and
// X-Stainless-Runtime-Version), the learned flavor value wins whenever it is
// non-empty and newer than or equal to the configured value, falling back to
// c.cfg.* only when the learned flavor is empty or older.
func freeIdentityHeaders(client *Client, flavor WireFlavor) []freeHeader {
	out := make([]freeHeader, 0, len(flavor.StaticHeaders)+1)
	for _, header := range flavor.StaticHeaders {
		val := header.Value
		switch stainlessHeaderName(strings.ToLower(header.Name)) {
		case stainlessHeaderPackageVersion:
			val = preferNewerSemverValue(val, client.cfg.StainlessPackageVersion)
		case stainlessHeaderRuntime:
			if v := strings.TrimSpace(client.cfg.StainlessRuntime); v != "" {
				val = v
			}
		case stainlessHeaderRuntimeVersion:
			val = preferNewerSemverValue(val, client.cfg.StainlessRuntimeVersion)
		case stainlessHeaderTimeout:
			val = client.stainlessTimeout()
		}

		out = append(out, freeHeader{key: header.Name, value: val})
	}

	// Runtime-only header not present in the captured flavor (per-process UUID).
	out = append(out, freeHeader{key: "X-Claude-Code-Session-Id", value: sessionID})

	return out
}

type semverTuple struct {
	major int
	minor int
	patch int
}

func preferNewerUserAgent(learned, configured string) string {
	learned = strings.TrimSpace(learned)
	configured = strings.TrimSpace(configured)
	if learned == "" {
		return configured
	}

	if configured == "" {
		return learned
	}

	learnedVer, learnedOK := parseUserAgentSemver(learned)
	configuredVer, configuredOK := parseUserAgentSemver(configured)

	return chooseNewerVersionValue(
		learned,
		learnedVer,
		learnedOK,
		configured,
		configuredVer,
		configuredOK,
	)
}

func preferNewerSemverValue(learned, configured string) string {
	learned = strings.TrimSpace(learned)
	configured = strings.TrimSpace(configured)
	if learned == "" {
		return configured
	}

	if configured == "" {
		return learned
	}

	learnedVer, learnedOK := parseSemverTuple(learned)
	configuredVer, configuredOK := parseSemverTuple(configured)

	return chooseNewerVersionValue(
		learned,
		learnedVer,
		learnedOK,
		configured,
		configuredVer,
		configuredOK,
	)
}

func chooseNewerVersionValue(
	learned string,
	learnedVer semverTuple,
	learnedOK bool,
	configured string,
	configuredVer semverTuple,
	configuredOK bool,
) string {
	if learnedOK && configuredOK {
		if compareSemverTuple(learnedVer, configuredVer) >= 0 {
			return learned
		}

		return configured
	}

	if !learnedOK && configuredOK {
		return configured
	}

	return learned
}

func parseUserAgentSemver(ua string) (semverTuple, bool) {
	var zero semverTuple
	_, rest, ok := strings.Cut(strings.TrimSpace(ua), "/")
	if !ok {
		return zero, false
	}

	if end := strings.IndexAny(rest, " ;("); end >= 0 {
		rest = rest[:end]
	}

	return parseSemverTuple(rest)
}

func parseSemverTuple(raw string) (semverTuple, bool) {
	var zero semverTuple
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return zero, false
	}

	if trimmed[0] == 'v' || trimmed[0] == 'V' {
		trimmed = trimmed[1:]
	}

	if cut := strings.IndexAny(trimmed, "-+"); cut >= 0 {
		trimmed = trimmed[:cut]
	}

	parts := strings.Split(trimmed, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return zero, false
	}

	var nums [3]int

	for idx, part := range parts {
		if part == "" {
			return zero, false
		}

		num, err := strconv.Atoi(part)
		if err != nil || num < 0 {
			return zero, false
		}

		nums[idx] = num
	}

	return semverTuple{major: nums[0], minor: nums[1], patch: nums[2]}, true
}

func compareSemverTuple(left, right semverTuple) int {
	if left.major != right.major {
		if left.major > right.major {
			return 1
		}

		return -1
	}

	if left.minor != right.minor {
		if left.minor > right.minor {
			return 1
		}

		return -1
	}

	if left.patch != right.patch {
		if left.patch > right.patch {
			return 1
		}

		return -1
	}

	return 0
}

func (c *Client) stainlessTimeout() string {
	if c.http.Timeout == 0 {
		return "600"
	}

	return strconv.Itoa(int(c.http.Timeout / time.Second))
}

// stainlessHeaderName enumerates the lowercase header names the
// Anthropic client tunes per the configured Stainless identity.
type stainlessHeaderName string

const (
	stainlessHeaderPackageVersion stainlessHeaderName = "x-stainless-package-version"
	stainlessHeaderRuntime        stainlessHeaderName = "x-stainless-runtime"
	stainlessHeaderRuntimeVersion stainlessHeaderName = "x-stainless-runtime-version"
	stainlessHeaderTimeout        stainlessHeaderName = "x-stainless-timeout"
)

// redactedHeaderName enumerates the lowercase header names that get
// scrubbed in [redactedOutboundHeaders] before they reach the log
// sink.
type redactedHeaderName string

const (
	redactedHeaderAuthorization      redactedHeaderName = "authorization"
	redactedHeaderXAPIKey            redactedHeaderName = "x-api-key"
	redactedHeaderCookie             redactedHeaderName = "cookie"
	redactedHeaderProxyAuthorization redactedHeaderName = "proxy-authorization"
)

// redactedOutboundHeaders returns a flat map[string]string of the
// headers we set on the outbound messages request, with secret
// values masked. Keys are lowercased so log diffs are deterministic
// and friendly to grep. Used by the anthropic.messages.request slog
// event so debug captures show exactly what we sent.
func redactedOutboundHeaders(headers http.Header) map[string]string {
	out := make(map[string]string, len(headers))
	for key, values := range headers {
		lowerKey := strings.ToLower(key)
		joined := strings.Join(values, ", ")
		switch redactedHeaderName(lowerKey) {
		case redactedHeaderAuthorization:
			out[lowerKey] = fmt.Sprintf("Bearer <redacted len=%d>", len(joined)-len("Bearer "))
		case redactedHeaderXAPIKey, redactedHeaderCookie, redactedHeaderProxyAuthorization:
			out[lowerKey] = "<redacted>"
		default:
			out[lowerKey] = joined
		}
	}

	return out
}
