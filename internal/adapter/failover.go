package adapter

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	adapterresolver "goodkind.io/clyde/internal/adapter/resolver"
	"goodkind.io/clyde/internal/authprofile"
)

const (
	defaultQuotaCooldown = 60 * time.Second
	defaultAuthCooldown  = 5 * time.Minute
)

type streamCommitReporter interface {
	streamCommitted() bool
}

type retryResettableWriter interface {
	resetForRetry()
}

func writerCommitted(writer adapterprovider.EventWriter) bool {
	reporter, ok := writer.(streamCommitReporter)

	return ok && reporter.streamCommitted()
}

func resetWriterForRetry(writer adapterprovider.EventWriter) {
	if resettable, ok := writer.(retryResettableWriter); ok {
		resettable.resetForRetry()
	}
}

func (s *Server) executeWithProfileFailover(
	ctx context.Context,
	provider adapterresolver.ProviderID,
	model string,
	requestID string,
	writer adapterprovider.EventWriter,
	classify func(error) *adapterError,
	attempt func(context.Context) (adapterprovider.Result, error),
) (adapterprovider.Result, error) {
	dispatcher := s.deps.AuthDispatcher
	if dispatcher == nil {
		return attempt(ctx)
	}

	providerKey := authprofile.ProviderKey(provider.String())

	profiles, resolveErr := dispatcher.ResolveProfiles(ctx, providerKey)
	if resolveErr != nil || len(profiles) <= 1 {
		return attempt(ctx)
	}

	cooldowns := dispatcher.Cooldowns()
	candidates := cooldowns.SelectCandidates(providerKey, profiles, model)

	var lastResult adapterprovider.Result
	var lastErr error

	for idx, profile := range candidates {
		if idx > 0 {
			resetWriterForRetry(writer)
		}

		hasFallback := idx < len(candidates)-1
		attemptCtx := authprofile.WithProfileOverride(ctx, providerKey, profile)
		attemptCtx = authprofile.WithHasFallbackProfile(attemptCtx, hasFallback)

		result, err := attempt(attemptCtx)
		if err == nil {
			cooldowns.Clear(providerKey, profile, model)

			return result, nil
		}

		lastResult = result
		lastErr = err

		if writerCommitted(writer) || isContextCancellationError(ctx, err) {
			return lastResult, lastErr
		}

		reason, until, status, eligible := classifyFailoverError(err, classify, cooldowns.Now())
		if !eligible {
			return lastResult, lastErr
		}

		recordProfileCooldown(cooldowns, providerKey, profile, model, reason, until)

		if hasFallback {
			s.logProfileFailover(
				ctx,
				requestID,
				providerKey,
				profile,
				candidates[idx+1],
				model,
				reason,
				status,
				until,
			)

			continue
		}

		s.log.WarnContext(
			ctx,
			"adapter.authprofile.pool_exhausted",
			"concern",
			"adapter.providers",
			"component",
			"adapter",
			"subcomponent",
			"profile_failover",
			"request_id",
			requestID,
			"provider",
			providerKey.String(),
			"model",
			model,
			"tried_count",
			len(candidates),
		)
	}

	return lastResult, lastErr
}

func isContextCancellationError(ctx context.Context, err error) bool {
	return ctx.Err() != nil ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func (s *Server) logProfileFailover(
	ctx context.Context,
	requestID string,
	provider authprofile.ProviderKey,
	profile authprofile.ProfileID,
	nextProfile authprofile.ProfileID,
	model string,
	reason authprofile.CooldownReason,
	status int,
	until time.Time,
) {
	s.log.InfoContext(
		ctx,
		"adapter.authprofile.failover",
		"concern",
		"adapter.providers",
		"component",
		"adapter",
		"subcomponent",
		"profile_failover",
		"request_id",
		requestID,
		"provider",
		provider.String(),
		"profile",
		profile.String(),
		"next_profile",
		nextProfile.String(),
		"model",
		model,
		"reason",
		string(reason),
		"status",
		status,
		"cooldown_until",
		until.UTC().Format(time.RFC3339),
	)
}

func recordProfileCooldown(
	cooldowns *authprofile.CooldownTracker,
	provider authprofile.ProviderKey,
	profile authprofile.ProfileID,
	model string,
	reason authprofile.CooldownReason,
	until time.Time,
) {
	if reason == authprofile.CooldownReasonAuth {
		cooldowns.RecordAuthCooldown(provider, profile, until)

		return
	}

	cooldowns.RecordQuotaCooldown(provider, profile, model, until)
}

func classifyFailoverError(
	err error,
	classify func(error) *adapterError,
	now time.Time,
) (authprofile.CooldownReason, time.Time, int, bool) {
	if errors.Is(err, os.ErrNotExist) {
		return authprofile.CooldownReasonAuth, now.Add(defaultAuthCooldown), 0, true
	}

	if classify == nil {
		return "", time.Time{}, 0, false
	}

	mapped := classify(err)
	if mapped == nil {
		return "", time.Time{}, 0, false
	}

	status := mapped.UpstreamStatus
	if status == 0 {
		status = mapped.HTTPStatus
	}

	if isQuotaFailoverError(mapped) {
		return authprofile.CooldownReasonQuota, quotaCooldownUntil(mapped, now), status, true
	}

	if isAuthFailoverError(mapped) {
		return authprofile.CooldownReasonAuth, now.Add(defaultAuthCooldown), status, true
	}

	return "", time.Time{}, 0, false
}

func isQuotaFailoverError(mapped *adapterError) bool {
	if mapped.Class == adapterErrorUpstreamRateLimited ||
		mapped.Class == adapterErrorUpstreamQuotaExhausted ||
		mapped.HTTPStatus == http.StatusTooManyRequests ||
		mapped.UpstreamStatus == http.StatusTooManyRequests {
		return true
	}

	return mapped.Original != nil && mapped.Original.Quota != nil
}

func isAuthFailoverError(mapped *adapterError) bool {
	return mapped.Class == adapterErrorUpstreamAuthFailed ||
		mapped.HTTPStatus == http.StatusUnauthorized ||
		mapped.HTTPStatus == http.StatusForbidden ||
		mapped.UpstreamStatus == http.StatusUnauthorized ||
		mapped.UpstreamStatus == http.StatusForbidden
}

func quotaCooldownUntil(mapped *adapterError, now time.Time) time.Time {
	if mapped.Original == nil {
		return now.Add(defaultQuotaCooldown)
	}

	if mapped.Original.Quota != nil && mapped.Original.Quota.ResetsAt != nil {
		resetAt := time.Unix(*mapped.Original.Quota.ResetsAt, 0)
		if resetAt.After(now) {
			return resetAt
		}
	}

	retryAfter := strings.TrimSpace(mapped.Original.RetryAfter)
	if seconds, err := strconv.Atoi(retryAfter); err == nil && seconds > 0 {
		return now.Add(time.Duration(seconds) * time.Second)
	}

	return now.Add(defaultQuotaCooldown)
}
