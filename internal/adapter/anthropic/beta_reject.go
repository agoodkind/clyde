package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"goodkind.io/clyde/internal/adapter/wireflags"
	"goodkind.io/clyde/internal/clock"
)

const (
	rejectedBetaPrefix   = "Unexpected value(s)"
	rejectedBetaSuffix   = "for the `anthropic-beta` header"
	safeguardsBetaPrefix = "evaluate-safeguards-"
)

type rejectedBetaErrorEnvelope struct {
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

// parseRejectedBetaFlags extracts rejected anthropic-beta token names from an
// Anthropic HTTP 400 error body or error string.
//
// Anthropic formats these errors as:
//
//	Unexpected value(s) `flag-a`, `flag-b` for the `anthropic-beta` header.
func parseRejectedBetaFlags(body []byte) []string {
	msg := extractErrorMessage(body)
	if msg == "" {
		return nil
	}

	// Unwrap nested JSON error bodies returned by proxy endpoints such as
	// count_tokens.
	if nested := extractErrorMessage([]byte(msg)); nested != "" {
		msg = nested
	}

	_, rest, hasPrefix := strings.Cut(msg, rejectedBetaPrefix)
	if !hasPrefix {
		return nil
	}

	segment, _, hasSuffix := strings.Cut(rest, rejectedBetaSuffix)
	if !hasSuffix {
		return nil
	}

	seen := make(map[string]struct{})
	var out []string

	for {
		_, afterOpen, hasOpen := strings.Cut(segment, "`")
		if !hasOpen {
			break
		}

		rawToken, afterClose, hasClose := strings.Cut(afterOpen, "`")
		if !hasClose {
			break
		}

		segment = afterClose
		token := strings.TrimSpace(rawToken)
		if token == "" {
			continue
		}

		lower := strings.ToLower(token)
		if _, dup := seen[lower]; dup {
			continue
		}

		seen[lower] = struct{}{}
		out = append(out, token)
	}

	return out
}

func extractErrorMessage(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}

	var env rejectedBetaErrorEnvelope
	if json.Unmarshal(trimmed, &env) == nil && strings.TrimSpace(env.Error.Message) != "" {
		return env.Error.Message
	}

	return string(trimmed)
}

func (c *Client) effectiveStripWireFlagsForRequest(beta string, hasSafeguards bool) []string {
	strip := c.effectiveStripWireFlags()
	if hasSafeguards || strings.TrimSpace(beta) == "" {
		return strip
	}

	var extra []string

	for part := range strings.SplitSeq(beta, ",") {
		trimmed := strings.TrimSpace(part)
		if strings.HasPrefix(strings.ToLower(trimmed), safeguardsBetaPrefix) {
			extra = append(extra, trimmed)
		}
	}

	if len(extra) == 0 {
		return strip
	}

	out := make([]string, 0, len(strip)+len(extra))
	out = append(out, strip...)
	out = append(out, extra...)

	return out
}

func (c *Client) effectiveStripWireFlags() []string {
	c.rejectedBetasMu.RLock()
	extraCount := len(c.rejectedBetas)
	if extraCount == 0 {
		c.rejectedBetasMu.RUnlock()

		return c.cfg.StripWireFlags
	}

	out := make([]string, 0, len(c.cfg.StripWireFlags)+extraCount)

	out = append(out, c.cfg.StripWireFlags...)
	for flag := range c.rejectedBetas {
		out = append(out, flag)
	}

	c.rejectedBetasMu.RUnlock()

	return out
}

func (c *Client) recordRejectedBetaFlags(flags []string) {
	if len(flags) == 0 {
		return
	}

	c.rejectedBetasMu.Lock()
	if c.rejectedBetas == nil {
		c.rejectedBetas = make(map[string]struct{}, len(flags))
	}

	for _, flag := range flags {
		normalized := strings.ToLower(strings.TrimSpace(flag))
		if normalized != "" {
			c.rejectedBetas[normalized] = struct{}{}
		}
	}

	c.rejectedBetasMu.Unlock()
}

func (c *Client) checkMessagesWireParity(
	ctx context.Context,
	req Request,
	headers http.Header,
	body []byte,
	flavor WireFlavor,
) {
	stripFlags := c.effectiveStripWireFlagsForRequest(flavor.AnthropicBeta, len(req.Safeguards) > 0)
	CheckWireParity(ctx, req.Model, headers, body, flavor, stripFlags)
}

func (c *Client) retryMessages(
	ctx context.Context,
	req Request,
	body []byte,
	flavor WireFlavor,
	resp *http.Response,
	httpReq *http.Request,
	postStarted time.Time,
) (*http.Response, time.Time) {
	resp, postStarted = c.retryWithOtherLogin(ctx, req, body, flavor, resp, postStarted)

	return c.retryWithoutRejectedBeta(ctx, req, body, flavor, resp, httpReq, postStarted)
}

func (c *Client) retryWithoutRejectedBeta(
	ctx context.Context,
	req Request,
	body []byte,
	flavor WireFlavor,
	resp *http.Response,
	httpReq *http.Request,
	postStarted time.Time,
) (*http.Response, time.Time) {
	if resp == nil || resp.StatusCode != http.StatusBadRequest {
		return resp, postStarted
	}

	sentBeta := ""
	if httpReq != nil {
		sentBeta = httpReq.Header.Get("Anthropic-Beta")
	}

	errBody := readDecodedBody(resp)
	restoreBody := func() {
		resp.Body = io.NopCloser(bytes.NewReader(errBody))
	}

	rejected := parseRejectedBetaFlags(errBody)
	if len(rejected) == 0 {
		restoreBody()

		return resp, postStarted
	}

	_, removed := wireflags.Suppress(sentBeta, rejected)
	if len(removed) == 0 {
		restoreBody()

		return resp, postStarted
	}

	c.recordRejectedBetaFlags(removed)
	anthropicRequestLog.Logger().WarnContext(
		ctx,
		"anthropic.messages.rejected_beta_retry",
		"concern",
		"adapter.providers.anthropic.request",
		"subcomponent",
		"anthropic",
		"model",
		req.Model,
		"rejected_betas",
		removed,
	)

	token, err := c.oauth.Token(ctx)
	if err != nil {
		restoreBody()

		return resp, postStarted
	}

	retryReq, err := c.buildMessagesRequest(ctx, req, body, token, flavor, 1)
	if err != nil {
		restoreBody()

		return resp, postStarted
	}

	retryStarted := clock.Now()
	retryResp, err := c.http.Do(retryReq)
	if retryResp != nil {
		decodeResponseBody(retryResp)
	}

	if err != nil || retryResp == nil {
		restoreBody()

		return resp, postStarted
	}

	return retryResp, retryStarted
}
