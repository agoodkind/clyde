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
	"goodkind.io/clyde/internal/mitm/capture"
)

const (
	rejectedBetaPrefix      = "Unexpected value(s)"
	rejectedBetaSuffix      = "for the `anthropic-beta` header"
	safeguardsBetaPrefix    = "evaluate-safeguards-"
	messageThreadsBetaPrefx = "message-threads-"
	maxWireHealRetries      = 2
	wireHealReasonMaxLen    = 256
)

type optionalSyntheticBodyField string

const (
	optionalBodyFieldThread      optionalSyntheticBodyField = "thread"
	optionalBodyFieldDiagnostics optionalSyntheticBodyField = "diagnostics"
	optionalBodyFieldDataFlow    optionalSyntheticBodyField = "data_flow"
	optionalBodyFieldSafeguards  optionalSyntheticBodyField = "safeguards"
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

// parseRejectedOptionalBodyField checks an Anthropic HTTP 400 error body for
// rejection of an optional synthetic body field (thread, diagnostics,
// data_flow, or safeguards). User-authored fields such as messages, system, or
// tools are never matched.
func parseRejectedOptionalBodyField(body []byte) string {
	msg := extractErrorMessage(body)
	if msg == "" {
		return ""
	}

	if nested := extractErrorMessage([]byte(msg)); nested != "" {
		msg = nested
	}

	field, detail, hasColon := strings.Cut(msg, ":")
	if !hasColon {
		return ""
	}

	normalized := strings.ToLower(strings.TrimSpace(field))
	if !isOptionalSyntheticBodyField(normalized) {
		return ""
	}

	lowerDetail := strings.ToLower(detail)
	if strings.Contains(lowerDetail, "extra inputs are not permitted") ||
		strings.Contains(lowerDetail, "does not match any of the expected tags") {
		return normalized
	}

	return ""
}

func isOptionalSyntheticBodyField(field string) bool {
	switch optionalSyntheticBodyField(field) {
	case optionalBodyFieldThread,
		optionalBodyFieldDiagnostics,
		optionalBodyFieldDataFlow,
		optionalBodyFieldSafeguards:
		return true
	default:
		return false
	}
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

func betaHasPrefix(betaHeader, prefix string) bool {
	for part := range strings.SplitSeq(betaHeader, ",") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(part)), prefix) {
			return true
		}
	}

	return false
}

func (c *Client) effectiveStripWireFlagsForRequest(
	ctx context.Context,
	model string,
	flavor WireFlavor,
	hasSafeguards bool,
) []string {
	strip := c.effectiveStripWireFlags(ctx, model, flavor)
	if hasSafeguards || strings.TrimSpace(flavor.AnthropicBeta) == "" {
		return strip
	}

	var extra []string

	for part := range strings.SplitSeq(flavor.AnthropicBeta, ",") {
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

func (c *Client) effectiveStripWireFlags(
	ctx context.Context,
	model string,
	flavor WireFlavor,
) []string {
	persisted := c.loadPersistedHealTargets(ctx, model, flavor, capture.WireHealStripBeta)

	c.rejectedBetasMu.RLock()
	extraCount := len(c.rejectedBetas) + len(persisted)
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
	out = append(out, persisted...)

	return out
}

func (c *Client) loadPersistedHealTargets(
	ctx context.Context,
	model string,
	flavor WireFlavor,
	kind capture.WireHealKind,
) []string {
	if c == nil || c.cfg.CaptureStore == nil {
		return nil
	}

	rules, err := c.cfg.CaptureStore.ActiveWireHealRules(
		ctx,
		FacetKey,
		anthropicWireUpstream,
		model,
		flavor.Slug,
		flavor.BaselineUpdatedAt,
	)
	if err != nil || len(rules) == 0 {
		return nil
	}

	var out []string

	for _, rule := range rules {
		if rule.Kind == kind && strings.TrimSpace(rule.Target) != "" {
			out = append(out, rule.Target)
		}
	}

	return out
}

func (c *Client) recordRejectedBetaFlags(
	ctx context.Context,
	model string,
	flavor WireFlavor,
	flags []string,
	reason string,
) {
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

	for _, flag := range flags {
		c.persistWireHealRule(ctx, model, flavor, capture.WireHealStripBeta, flag, reason)
	}
}

func (c *Client) recordOmittedBodyField(
	ctx context.Context,
	model string,
	flavor WireFlavor,
	field string,
	reason string,
) {
	normalized := strings.ToLower(strings.TrimSpace(field))
	if !isOptionalSyntheticBodyField(normalized) {
		return
	}

	key := wireHealFieldMemoryKey(model, flavor.Slug, normalized)
	c.rejectedBetasMu.Lock()
	if c.omittedFields == nil {
		c.omittedFields = make(map[string]struct{})
	}

	c.omittedFields[key] = struct{}{}
	c.rejectedBetasMu.Unlock()

	c.persistWireHealRule(ctx, model, flavor, capture.WireHealOmitBodyField, normalized, reason)
}

func wireHealFieldMemoryKey(model, flavorSlug, field string) string {
	return strings.TrimSpace(model) + "|" + strings.TrimSpace(flavorSlug) + "|" + field
}

func (c *Client) persistWireHealRule(
	ctx context.Context,
	model string,
	flavor WireFlavor,
	kind capture.WireHealKind,
	target string,
	reason string,
) {
	if c == nil || c.cfg.CaptureStore == nil || !c.cfg.CaptureStore.WriterReady() {
		return
	}

	var baselineTS int64
	if !flavor.BaselineUpdatedAt.IsZero() {
		baselineTS = flavor.BaselineUpdatedAt.UnixNano()
	}

	_ = c.cfg.CaptureStore.PutWireHealRule(
		ctx,
		capture.WireHealRule{
			Provider:          FacetKey,
			Upstream:          anthropicWireUpstream,
			Model:             model,
			FlavorSlug:        flavor.Slug,
			Kind:              kind,
			Target:            target,
			Reason:            truncate(reason, wireHealReasonMaxLen),
			BaselineUpdatedAt: baselineTS,
			FirstSeen:         0,
			LastSeen:          0,
			HitCount:          0,
		},
	)
}

// applyWireHealingToRequest couples optional synthetic body fields to the
// resolved flavor's effective beta header and applies persisted or in-memory
// omit_body_field heal rules.
func (c *Client) applyWireHealingToRequest(
	ctx context.Context,
	req *Request,
	flavor WireFlavor,
) {
	if req == nil {
		return
	}

	stripFlags := c.effectiveStripWireFlagsForRequest(
		ctx,
		req.Model,
		flavor,
		len(req.Safeguards) > 0,
	)
	effectiveBeta, _ := wireflags.Suppress(flavor.AnthropicBeta, stripFlags)

	if req.Thread != nil && !betaHasPrefix(effectiveBeta, messageThreadsBetaPrefx) {
		req.Thread = nil
	}

	for _, field := range c.activeOmittedBodyFields(ctx, req.Model, flavor) {
		clearOptionalSyntheticBodyField(req, field)
	}
}

func (c *Client) activeOmittedBodyFields(
	ctx context.Context,
	model string,
	flavor WireFlavor,
) []string {
	out := c.loadPersistedHealTargets(ctx, model, flavor, capture.WireHealOmitBodyField)
	prefix := strings.TrimSpace(model) + "|" + strings.TrimSpace(flavor.Slug) + "|"

	c.rejectedBetasMu.RLock()

	for key := range c.omittedFields {
		if field, hasKey := strings.CutPrefix(key, prefix); hasKey {
			out = append(out, field)
		}
	}

	c.rejectedBetasMu.RUnlock()

	return out
}

func clearOptionalSyntheticBodyField(req *Request, field string) bool {
	if req == nil {
		return false
	}

	switch optionalSyntheticBodyField(field) {
	case optionalBodyFieldThread:
		if req.Thread == nil {
			return false
		}

		req.Thread = nil

		return true
	case optionalBodyFieldDiagnostics:
		if req.Diagnostics == nil {
			return false
		}

		req.Diagnostics = nil

		return true
	case optionalBodyFieldDataFlow:
		if req.DataFlow == nil {
			return false
		}

		req.DataFlow = nil

		return true
	case optionalBodyFieldSafeguards:
		if len(req.Safeguards) == 0 {
			return false
		}

		req.Safeguards = nil

		return true
	default:
		return false
	}
}

func (c *Client) checkMessagesWireParity(
	ctx context.Context,
	req Request,
	headers http.Header,
	body []byte,
	flavor WireFlavor,
) {
	stripFlags := c.effectiveStripWireFlagsForRequest(
		ctx,
		req.Model,
		flavor,
		len(req.Safeguards) > 0,
	)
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

	return c.healRejectedRequest(ctx, req, body, flavor, resp, httpReq, postStarted)
}

func (c *Client) healRejectedRequest(
	ctx context.Context,
	req Request,
	body []byte,
	flavor WireFlavor,
	resp *http.Response,
	httpReq *http.Request,
	postStarted time.Time,
) (*http.Response, time.Time) {
	currentReq := req
	currentBody := body
	currentResp := resp
	currentHTTPReq := httpReq
	currentStarted := postStarted

	for attempt := 1; attempt <= maxWireHealRetries; attempt++ {
		if currentResp == nil ||
			(currentResp.StatusCode != http.StatusBadRequest &&
				currentResp.StatusCode != http.StatusNotFound) {
			return currentResp, currentStarted
		}

		errBody := readDecodedBody(currentResp)
		restoreBody := func() {
			currentResp.Body = io.NopCloser(bytes.NewReader(errBody))
		}

		var healed bool
		var nextBody []byte
		if currentResp.StatusCode == http.StatusNotFound {
			healed, nextBody = applyMissingThreadHeal(ctx, &currentReq, flavor, errBody)
		} else {
			healed, nextBody = c.applyHTTP400Heal(
				ctx,
				&currentReq,
				currentBody,
				flavor,
				currentHTTPReq,
				errBody,
			)
		}

		if !healed {
			restoreBody()

			return currentResp, currentStarted
		}

		token, err := c.oauth.Token(ctx)
		if err != nil {
			restoreBody()

			return currentResp, currentStarted
		}

		retryReq, err := c.buildMessagesRequest(ctx, currentReq, nextBody, token, flavor, attempt)
		if err != nil {
			restoreBody()

			return currentResp, currentStarted
		}

		retryStarted := clock.Now()
		retryResp, err := c.http.Do(retryReq)
		if retryResp != nil {
			decodeResponseBody(retryResp)
		}

		if err != nil || retryResp == nil {
			restoreBody()

			return currentResp, currentStarted
		}

		currentBody = nextBody
		currentHTTPReq = retryReq
		currentResp = retryResp
		currentStarted = retryStarted
	}

	return currentResp, currentStarted
}

func applyMissingThreadHeal(
	ctx context.Context,
	req *Request,
	flavor WireFlavor,
	errBody []byte,
) (bool, []byte) {
	if req == nil || req.Thread == nil || req.Thread.Type != ThreadTypeContinue {
		return false, nil
	}

	if !isMissingThreadStateError(errBody) {
		return false, nil
	}

	req.Thread = &Thread{
		Type:              ThreadTypeCreate,
		PreviousMessageID: "",
	}
	anthropicRequestLog.Logger().WarnContext(
		ctx,
		"anthropic.wire.self_healed",
		"concern",
		"adapter.providers.anthropic.request",
		"subcomponent",
		"anthropic",
		"model",
		req.Model,
		"flavor_slug",
		flavor.Slug,
		"kind",
		"recreate_thread",
		"targets",
		[]string{string(optionalBodyFieldThread)},
	)

	remarshaled, err := json.Marshal(req)
	if err != nil {
		return false, nil
	}

	return true, remarshaled
}

func isMissingThreadStateError(errBody []byte) bool {
	lower := strings.ToLower(string(errBody))

	return strings.Contains(lower, "no thread state was found")
}

func (c *Client) applyHTTP400Heal(
	ctx context.Context,
	req *Request,
	currentBody []byte,
	flavor WireFlavor,
	httpReq *http.Request,
	errBody []byte,
) (bool, []byte) {
	sentBeta := ""
	if httpReq != nil {
		sentBeta = httpReq.Header.Get("Anthropic-Beta")
	}

	if rejected := parseRejectedBetaFlags(errBody); len(rejected) > 0 {
		if _, removed := wireflags.Suppress(sentBeta, rejected); len(removed) > 0 {
			reason := extractErrorMessage(errBody)
			c.recordRejectedBetaFlags(ctx, req.Model, flavor, removed, reason)
			anthropicRequestLog.Logger().WarnContext(
				ctx,
				"anthropic.wire.self_healed",
				"concern",
				"adapter.providers.anthropic.request",
				"subcomponent",
				"anthropic",
				"model",
				req.Model,
				"flavor_slug",
				flavor.Slug,
				"kind",
				string(capture.WireHealStripBeta),
				"targets",
				removed,
			)
			c.applyWireHealingToRequest(ctx, req, flavor)
			if remarshaled, err := json.Marshal(req); err == nil {
				return true, remarshaled
			}

			return true, currentBody
		}
	}

	if rejectedField := parseRejectedOptionalBodyField(errBody); rejectedField != "" {
		if clearOptionalSyntheticBodyField(req, rejectedField) {
			reason := extractErrorMessage(errBody)
			c.recordOmittedBodyField(ctx, req.Model, flavor, rejectedField, reason)
			anthropicRequestLog.Logger().WarnContext(
				ctx,
				"anthropic.wire.self_healed",
				"concern",
				"adapter.providers.anthropic.request",
				"subcomponent",
				"anthropic",
				"model",
				req.Model,
				"flavor_slug",
				flavor.Slug,
				"kind",
				string(capture.WireHealOmitBodyField),
				"target",
				rejectedField,
			)
			remarshaled, err := json.Marshal(req)
			if err == nil {
				return true, remarshaled
			}
		}
	}

	return false, currentBody
}
