package anthropic

import (
	"context"
	"io"
	"net/http"
	"time"

	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/clock"
)

const (
	authRetryEvent  = "anthropic.messages.auth_retry"
	usageRetryEvent = "anthropic.messages.usage_retry"
)

func (c *Client) retryWithOtherLogin(
	ctx context.Context,
	req Request,
	body []byte,
	flavor WireFlavor,
	resp *http.Response,
	postStarted time.Time,
) (*http.Response, time.Time) {
	status := c.recordUsage(ctx, resp)
	failedToken := requestToken(resp)

	var event, nextToken string

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		event = authRetryEvent
		nextToken = c.recoverTokenAfter401(ctx, req.Model, failedToken)
	case resp.StatusCode == http.StatusTooManyRequests && status == unifiedStatusRejected:
		event = usageRetryEvent
		nextToken = c.nextLoginAfterUsageLimit(ctx, req.Model, failedToken)
	default:
		return resp, postStarted
	}

	if nextToken == "" {
		if authprofile.HasFallbackProfileFromContext(ctx) {
			anthropicRequestLog.Logger().DebugContext(
				ctx,
				event+"_yielded_to_fallback",
				"concern",
				"adapter.providers.anthropic.request",
				"subcomponent",
				"anthropic",
				"model",
				req.Model,
				"status",
				resp.StatusCode,
			)
		}

		return resp, postStarted
	}

	retried, retryStarted, ok := c.resend(ctx, req, body, nextToken, flavor, event)
	if !ok {
		return resp, postStarted
	}

	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	c.recordUsage(ctx, retried)

	return retried, retryStarted
}

func (c *Client) resend(
	ctx context.Context,
	req Request,
	body []byte,
	token string,
	flavor WireFlavor,
	event string,
) (*http.Response, time.Time, bool) {
	log := anthropicRequestLog.Logger()

	retryReq, err := c.buildMessagesRequest(ctx, req, body, token, flavor, 1)
	if err != nil {
		return nil, time.Time{}, false
	}

	retryStarted := clock.Now()

	retryResp, err := c.http.Do(retryReq)
	if err != nil {
		log.WarnContext(
			ctx,
			event+"_post_failed",
			"concern",
			"adapter.providers.anthropic.request",
			"subcomponent",
			"anthropic",
			"model",
			req.Model,
			"err",
			err.Error(),
		)

		return nil, time.Time{}, false
	}

	decodeResponseBody(retryResp)
	log.InfoContext(
		ctx,
		event+"_sent",
		"concern",
		"adapter.providers.anthropic.request",
		"subcomponent",
		"anthropic",
		"model",
		req.Model,
		"status",
		retryResp.StatusCode,
		"duration_ms",
		clock.Since(retryStarted).Milliseconds(),
	)

	return retryResp, retryStarted, true
}

func (c *Client) recoverTokenAfter401(
	ctx context.Context,
	model string,
	failedToken string,
) string {
	refresher, ok := c.oauth.(OAuthRefresher)
	if !ok {
		logRetrySkipped(ctx, model, "auth_refresh_unavailable")

		return ""
	}

	if rejecter, canReject := c.oauth.(TokenRejecter); canReject {
		rejecter.RejectToken(ctx, failedToken)
	}

	freshToken, err := refresher.ForceRefresh(ctx)
	if err != nil {
		logRetrySkipped(ctx, model, err.Error())

		return ""
	}

	if freshToken == "" || freshToken == failedToken {
		logRetrySkipped(ctx, model, "token_unchanged")

		return ""
	}

	return freshToken
}

func logRetrySkipped(ctx context.Context, model string, reason string) {
	anthropicRequestLog.Logger().WarnContext(
		ctx,
		authRetryEvent+"_skipped",
		"concern",
		"adapter.providers.anthropic.request",
		"subcomponent",
		"anthropic",
		"model",
		model,
		"reason",
		reason,
	)
}
