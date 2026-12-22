package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"goodkind.io/clyde/internal/adapter/errcontract"
	"goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/adapter/quota"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/mitm/capture"
	"goodkind.io/gklog/correlation"
)

// ReadUsage reads the Codex account limits for the selected login.
//
// Results:
//   - snapshot: five-hour or weekly measurements reported by the account.
//   - error: missing credentials, request failure or invalid quota data.
func (p *Provider) ReadUsage(ctx context.Context) (quota.UsageSnapshot, error) {
	if err := ctx.Err(); err != nil {
		slog.WarnContext(ctx, "adapter.codex.quota_canceled")

		return quota.UsageSnapshot{}, fmt.Errorf("start Codex quota read: %w", err)
	}

	if p == nil || p.auth == nil {
		return quota.UsageSnapshot{}, provider.ErrAuthMissing
	}

	token, accountID, err := p.usageCredentials(ctx)
	if err != nil {
		return quota.UsageSnapshot{}, err
	}

	if strings.TrimSpace(token) == "" || strings.TrimSpace(accountID) == "" {
		return quota.UsageSnapshot{}, provider.ErrAuthMissing
	}

	key := sha256StringHex(accountID + "\x00" + token)

	result, err := p.usage.Read(
		ctx,
		key,
		p.now,
		func() (quota.UsageSnapshot, error) {
			payload, err := readWhamUsage(
				ctx,
				usageWarningProbeConfig{
					HTTPClient: p.httpClient,
					BaseURL:    codexBaseURL(p.cfg.BaseURL),
					Token:      token,
					AccountID:  accountID,
					Now:        p.now,
				},
				p.captureStore,
			)
			if err != nil {
				return quota.UsageSnapshot{}, err
			}

			return payload.RateLimit.snapshot(p.now())
		},
	)
	if err != nil {
		slog.WarnContext(ctx, "adapter.codex.quota_failed")

		return quota.UsageSnapshot{}, fmt.Errorf("read Codex account quota: %w", err)
	}

	return result, nil
}

func (p *Provider) usageCredentials(ctx context.Context) (string, string, error) {
	if source, ok := p.auth.(authprofile.AccountTokenSource); ok {
		token, accountID, err := source.AccountToken(ctx)
		if err != nil {
			slog.WarnContext(ctx, "adapter.codex.quota_login_failed")

			return "", "", fmt.Errorf("resolve Codex quota login: %w", err)
		}

		return token, accountID, nil
	}

	token, err := p.auth.Token(ctx)
	if err != nil {
		slog.WarnContext(ctx, "adapter.codex.quota_token_failed")

		return "", "", fmt.Errorf("resolve Codex quota token: %w", err)
	}

	accountID, err := p.rawResponsesAccountID(ctx)
	if err != nil {
		return "", "", err
	}

	return token, accountID, nil
}

func (limits whamRateLimit) snapshot(now time.Time) (quota.UsageSnapshot, error) {
	var result quota.UsageSnapshot

	for _, window := range []*whamUsageWindow{limits.PrimaryWindow, limits.SecondaryWindow} {
		if window == nil {
			continue
		}

		// A Codex plan with only a weekly allowance reports it in the primary slot.
		seconds := window.LimitWindowSeconds
		if seconds != int64(quota.FiveHours/time.Second) &&
			seconds != int64(quota.Week/time.Second) {
			continue
		}

		if window.UsedPercent == nil || (window.ResetAt != nil && *window.ResetAt <= 0) {
			return quota.UsageSnapshot{}, quota.ErrInvalidUsage
		}

		if window.ResetAt == nil && window.ResetAfterSeconds != nil &&
			(*window.ResetAfterSeconds <= 0 || *window.ResetAfterSeconds > seconds) {
			return quota.UsageSnapshot{}, quota.ErrInvalidUsage
		}

		measurement := quota.UsageWindow{
			Duration:    time.Duration(seconds) * time.Second,
			UsedPercent: *window.UsedPercent,
			ResetsAt:    nil,
		}

		if window.ResetAt != nil || window.ResetAfterSeconds != nil {
			reset := usageWindowResetAt(window, now)
			measurement.ResetsAt = &reset
		}

		result.Windows = append(result.Windows, measurement)
	}

	return result, nil
}

// UsageFailure classifies a rejected usage read without its response body.
//
// Results:
//   - status: upstream HTTP status.
//   - class: adapter error category.
//   - code: empty because the quota API does not require a provider code.
//   - message: HTTP status text.
func (e *UpstreamStatusError) UsageFailure() (int, errcontract.UpstreamCodeClass, string, string) {
	class := errcontract.UpstreamClassServerError
	switch {
	case e.Status == http.StatusTooManyRequests:
		class = errcontract.UpstreamClassRateLimit
	case e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden:
		class = errcontract.UpstreamClassAuth
	case e.Status >= http.StatusBadRequest && e.Status < http.StatusInternalServerError:
		class = errcontract.UpstreamClassInvalidRequest
	}

	return e.Status, class, "", http.StatusText(e.Status)
}

// Record only numeric fields. A full reply can identify the subscriber.
func captureQuota(
	ctx context.Context,
	store *capture.Store,
	req *http.Request,
	started time.Time,
	payload whamUsageResponse,
) {
	body, err := json.Marshal(payload)
	if err != nil {
		slog.WarnContext(ctx, "adapter.codex.quota_capture_failed", "err", err)

		return
	}

	recordCodexEgress(
		store,
		correlation.FromContext(ctx),
		codexEgressRecord{
			concern:           captureQuotaConcern,
			url:               req.URL.String(),
			method:            req.Method,
			reqType:           "",
			respType:          captureJSON,
			upstreamRequestID: "",
			sessionID:         "",
			status:            http.StatusOK,
			reqHeaders:        nil,
			respHeaders:       nil,
			reqBody:           nil,
			respBody:          body,
			started:           started,
		},
	)
}
