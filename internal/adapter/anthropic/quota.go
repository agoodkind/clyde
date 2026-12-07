package anthropic

import (
	"context"
	"net/http"
	"strings"
	"time"
)

const unifiedStatusRejected = "rejected"

var usageResetHeaders = [...]string{
	"Anthropic-Ratelimit-Unified-5h-Reset",
	"Anthropic-Ratelimit-Unified-7d-Reset",
}

type loginUsage struct {
	resets       [len(usageResetHeaders)]time.Time
	blockedUntil time.Time
}

type usageRecorder interface {
	recordLoginUsage(token string, usage loginUsage)
}

func unifiedStatus(header http.Header) string {
	return strings.ToLower(strings.TrimSpace(header.Get("Anthropic-Ratelimit-Unified-Status")))
}

func loginUsageFromHeaders(header http.Header, status string) loginUsage {
	var usage loginUsage

	for index, name := range usageResetHeaders {
		usage.resets[index] = parseUnix(header.Get(name))
	}

	if status != unifiedStatusRejected {
		return usage
	}

	usage.blockedUntil = parseUnix(header.Get("Anthropic-Ratelimit-Unified-Reset"))
	if !usage.blockedUntil.IsZero() {
		return usage
	}

	for _, reset := range usage.resets {
		if reset.After(usage.blockedUntil) {
			usage.blockedUntil = reset
		}
	}

	return usage
}

func (u loginUsage) blocked(now time.Time) bool {
	return now.Before(u.blockedUntil)
}

func (u loginUsage) nextReset(now time.Time) time.Time {
	var next time.Time

	for _, reset := range u.resets {
		if reset.After(now) {
			next = earliestReset(next, reset)
		}
	}

	return next
}

func (c *Client) recordUsage(resp *http.Response) string {
	status := unifiedStatus(resp.Header)
	if status == "" {
		return ""
	}

	if recorder, ok := c.oauth.(usageRecorder); ok {
		recorder.recordLoginUsage(requestToken(resp), loginUsageFromHeaders(resp.Header, status))
	}

	return status
}

func requestToken(resp *http.Response) string {
	if resp.Request == nil {
		return ""
	}

	return strings.TrimPrefix(resp.Request.Header.Get("Authorization"), "Bearer ")
}

func (c *Client) nextLoginAfterUsageLimit(
	ctx context.Context,
	model string,
	failedToken string,
) string {
	nextToken, err := c.oauth.Token(ctx)
	if err == nil && nextToken != "" && nextToken != failedToken {
		return nextToken
	}

	anthropicRequestLog.Logger().InfoContext(
		ctx,
		"anthropic.messages.usage_retry_skipped",
		"concern",
		"adapter.providers.anthropic.request",
		"subcomponent",
		"anthropic",
		"model",
		model,
		"reason",
		"no_other_login",
	)

	return ""
}
