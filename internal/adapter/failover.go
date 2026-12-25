package adapter

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"goodkind.io/clyde/internal/adapter/errcontract"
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

type profileFailoverContext struct {
	cooldowns    *authprofile.CooldownTracker
	providerKey  authprofile.ProviderKey
	candidates   []authprofile.ProfileID
	profileCount int
	model        string
	requestID    string
	writer       adapterprovider.EventWriter
	classify     func(error) *adapterError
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
	if resolveErr != nil || len(profiles) == 0 {
		return attempt(ctx)
	}

	cooldowns := dispatcher.Cooldowns()
	candidates := cooldowns.SelectCandidates(providerKey, profiles, model)
	if len(candidates) == 0 {
		return adapterprovider.Result{}, s.allProfilesSuspendedError(
			ctx,
			cooldowns,
			providerKey,
			profiles[0],
			model,
			requestID,
		)
	}

	failoverCtx := profileFailoverContext{
		cooldowns:    cooldowns,
		providerKey:  providerKey,
		candidates:   candidates,
		profileCount: len(profiles),
		model:        model,
		requestID:    requestID,
		writer:       writer,
		classify:     classify,
	}

	var lastResult adapterprovider.Result
	var lastErr error

	for idx, profile := range candidates {
		if idx > 0 {
			resetWriterForRetry(writer)
		}

		hasFallback := idx < len(candidates)-1
		attemptCtx := prepareProfileAttemptCtx(
			ctx,
			providerKey,
			profile,
			len(profiles),
			hasFallback,
		)

		result, err := attempt(attemptCtx)
		if err == nil {
			cooldowns.Clear(providerKey, profile, model)

			return result, nil
		}

		lastResult = result
		lastErr = err

		if !s.shouldContinueFailover(ctx, failoverCtx, idx, profile, err) {
			return lastResult, lastErr
		}
	}

	return lastResult, lastErr
}

func (s *Server) shouldContinueFailover(
	ctx context.Context,
	failover profileFailoverContext,
	idx int,
	profile authprofile.ProfileID,
	err error,
) bool {
	if writerCommitted(failover.writer) || isContextCancellationError(ctx, err) {
		return false
	}

	hasFallback := idx < len(failover.candidates)-1

	if isAccountSuspendedError(err) {
		s.recordSuspendedProfile(
			ctx,
			failover.cooldowns,
			failover.providerKey,
			profile,
			failover.model,
			failover.requestID,
			err,
		)

		return hasFallback
	}

	if failover.profileCount <= 1 {
		return false
	}

	reason, until, status, eligible := classifyFailoverError(
		err,
		failover.classify,
		failover.cooldowns.Now(),
	)
	if !eligible {
		return false
	}

	recordProfileCooldown(
		failover.cooldowns,
		failover.providerKey,
		profile,
		failover.model,
		reason,
		until,
	)

	if hasFallback {
		s.logProfileFailover(
			ctx,
			failover.requestID,
			failover.providerKey,
			profile,
			failover.candidates[idx+1],
			failover.model,
			reason,
			status,
			until,
		)

		return true
	}

	s.logPoolExhausted(
		ctx,
		failover.requestID,
		failover.providerKey,
		failover.model,
		len(failover.candidates),
	)

	return false
}

func prepareProfileAttemptCtx(
	ctx context.Context,
	providerKey authprofile.ProviderKey,
	profile authprofile.ProfileID,
	profileCount int,
	hasFallback bool,
) context.Context {
	if profileCount <= 1 {
		return ctx
	}

	attemptCtx := authprofile.WithProfileOverride(ctx, providerKey, profile)

	return authprofile.WithHasFallbackProfile(attemptCtx, hasFallback)
}

func (s *Server) allProfilesSuspendedError(
	ctx context.Context,
	cooldowns *authprofile.CooldownTracker,
	providerKey authprofile.ProviderKey,
	profile authprofile.ProfileID,
	model string,
	requestID string,
) *adapterError {
	reason, _ := cooldowns.IsSuspended(providerKey, profile)
	if reason == "" {
		reason = "account is suspended and quarantined from upstream requests"
	}

	s.log.WarnContext(
		ctx,
		"adapter.authprofile.all_profiles_suspended",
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
	)

	return newAdapterError(adapterErrorUpstreamAuthFailed, reason)
}

func (s *Server) recordSuspendedProfile(
	ctx context.Context,
	cooldowns *authprofile.CooldownTracker,
	providerKey authprofile.ProviderKey,
	profile authprofile.ProfileID,
	model string,
	requestID string,
	err error,
) {
	cooldowns.RecordSuspended(providerKey, profile, err.Error())
	s.log.WarnContext(
		ctx,
		"adapter.authprofile.suspended",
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
		"profile",
		profile.String(),
		"model",
		model,
		"err",
		err.Error(),
	)
}

func (s *Server) logPoolExhausted(
	ctx context.Context,
	requestID string,
	providerKey authprofile.ProviderKey,
	model string,
	triedCount int,
) {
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
		triedCount,
	)
}

func isAccountSuspendedError(err error) bool {
	var suspension errcontract.AccountSuspension

	return errors.As(err, &suspension) && suspension.AccountSuspended()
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
