package authprofile

import (
	"strings"
	"sync"
	"time"
)

// CooldownReason classifies why a login profile is temporarily skipped.
type CooldownReason string

const (
	// CooldownReasonQuota records a per-model quota or rate-limit cooldown.
	CooldownReasonQuota CooldownReason = "quota"
	// CooldownReasonAuth records a per-profile auth or refresh cooldown.
	CooldownReasonAuth CooldownReason = "auth"
	// CooldownReasonSuspended records a permanent in-memory quarantine for a
	// disabled or suspended account.
	CooldownReasonSuspended CooldownReason = "suspended"
)

type quotaCooldownKey struct {
	provider ProviderKey
	profile  ProfileID
	model    string
}

type authCooldownKey struct {
	provider ProviderKey
	profile  ProfileID
}

// CooldownTracker tracks temporary profile cooldowns in memory across all
// adapter listeners and login pools.
//
// Quota cooldowns are scoped by (provider, profile, model). Auth cooldowns are
// scoped by (provider, profile) across all models.
type CooldownTracker struct {
	mu        sync.Mutex
	now       func() time.Time
	quota     map[quotaCooldownKey]time.Time
	auth      map[authCooldownKey]time.Time
	suspended map[authCooldownKey]string
}

// NewCooldownTracker constructs a thread-safe in-memory cooldown tracker.
//
// When now is nil, NewCooldownTracker uses [time.Now].
//
// Results:
//   - tracker: initialized CooldownTracker ready for concurrent calls.
func NewCooldownTracker(now func() time.Time) *CooldownTracker {
	if now == nil {
		now = time.Now
	}

	return &CooldownTracker{
		mu:        sync.Mutex{},
		now:       now,
		quota:     make(map[quotaCooldownKey]time.Time),
		auth:      make(map[authCooldownKey]time.Time),
		suspended: make(map[authCooldownKey]string),
	}
}

// Now returns the current timestamp from the tracker's configured clock.
//
// Callers use Now when computing cooldown expiration timestamps so expiry
// checks and deadline calculations share one clock.
//
// Results:
//   - current: current time from the tracker clock, or [time.Now] when nil.
func (tracker *CooldownTracker) Now() time.Time {
	if tracker == nil || tracker.now == nil {
		return time.Now()
	}

	return tracker.now()
}

// RecordQuotaCooldown marks (provider, profile, model) as cooled down until
// until.
//
// Callers invoke RecordQuotaCooldown after a quota or HTTP 429 error so later
// requests for the same model skip the exhausted profile until its reset time.
//
// Effect:
//   - records ("antigravity", "turnsandcolds", "gemini-2.5-pro") until reset.
func (tracker *CooldownTracker) RecordQuotaCooldown(
	provider ProviderKey,
	profile ProfileID,
	model string,
	until time.Time,
) {
	if tracker == nil || !until.After(tracker.now()) {
		return
	}

	key := quotaCooldownKey{
		provider: provider,
		profile:  profile,
		model:    strings.TrimSpace(model),
	}

	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	if existing, ok := tracker.quota[key]; !ok || until.After(existing) {
		tracker.quota[key] = until
	}
}

// RecordAuthCooldown marks (provider, profile) as cooled down across all
// models until until.
//
// Callers invoke RecordAuthCooldown after an HTTP 401, HTTP 403, or token
// refresh failure so later requests skip the broken profile on every model.
//
// Effect:
//   - stores ("antigravity", "turnsandcolds") -> 2026-12-24T05:10:00Z.
func (tracker *CooldownTracker) RecordAuthCooldown(
	provider ProviderKey,
	profile ProfileID,
	until time.Time,
) {
	if tracker == nil || !until.After(tracker.now()) {
		return
	}

	key := authCooldownKey{
		provider: provider,
		profile:  profile,
	}

	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	if existing, ok := tracker.auth[key]; !ok || until.After(existing) {
		tracker.auth[key] = until
	}
}

// RecordSuspended quarantines (provider, profile) across all models until
// daemon reload or an explicit Clear call.
//
// Callers invoke RecordSuspended after an upstream Terms of Service or account
// suspension rejection so later requests do not keep contacting upstream with
// the disabled account.
//
// Effect:
//   - quarantines ("antigravity", "default") until reload or Clear.
func (tracker *CooldownTracker) RecordSuspended(
	provider ProviderKey,
	profile ProfileID,
	reason string,
) {
	if tracker == nil {
		return
	}

	key := authCooldownKey{
		provider: provider,
		profile:  profile,
	}

	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	if tracker.suspended == nil {
		tracker.suspended = make(map[authCooldownKey]string)
	}

	tracker.suspended[key] = strings.TrimSpace(reason)
}

// IsSuspended reports whether (provider, profile) is quarantined as suspended.
//
// Results:
//   - reason: recorded suspension message when quarantined.
//   - suspended: true when the profile is quarantined.
func (tracker *CooldownTracker) IsSuspended(
	provider ProviderKey,
	profile ProfileID,
) (string, bool) {
	if tracker == nil {
		return "", false
	}

	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	reason, ok := tracker.suspended[authCooldownKey{provider: provider, profile: profile}]

	return reason, ok
}

// IsCooledDown reports whether (provider, profile, model) has an active auth
// or quota cooldown.
//
// Expired entries are removed lazily during lookup.
//
// Results:
//   - until: active cooldown expiration timestamp, or zero when not cooled.
//   - reason: CooldownReasonAuth or CooldownReasonQuota when cooled.
//   - cooled: true when an unexpired cooldown applies.
func (tracker *CooldownTracker) IsCooledDown(
	provider ProviderKey,
	profile ProfileID,
	model string,
) (time.Time, CooldownReason, bool) {
	if tracker == nil {
		return time.Time{}, "", false
	}

	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	return tracker.cooldownLocked(provider, profile, model, tracker.now())
}

// Clear removes active quota and auth cooldowns for (provider, profile, model)
// after a successful request.
//
// Callers invoke Clear when an attempt succeeds so a recovered profile resumes
// taking primary priority immediately.
//
// Effect:
//   - removes active cooldowns for ("antigravity", "turnsandcolds").
func (tracker *CooldownTracker) Clear(
	provider ProviderKey,
	profile ProfileID,
	model string,
) {
	if tracker == nil {
		return
	}

	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	delete(tracker.auth, authCooldownKey{provider: provider, profile: profile})
	delete(tracker.suspended, authCooldownKey{provider: provider, profile: profile})
	delete(
		tracker.quota,
		quotaCooldownKey{
			provider: provider,
			profile:  profile,
			model:    strings.TrimSpace(model),
		},
	)
}

// SelectCandidates filters profiles in priority order, returning all
// non-cooled-down profiles for (provider, model).
//
// When every profile in profiles is currently cooled down, SelectCandidates
// returns a single-element slice containing the profile whose cooldown expires
// soonest, breaking ties by configured priority order.
//
// Results:
//   - candidates: ordered profiles to attempt for the request.
func (tracker *CooldownTracker) SelectCandidates(
	provider ProviderKey,
	profiles []ProfileID,
	model string,
) []ProfileID {
	if len(profiles) == 0 {
		return nil
	}

	if tracker == nil {
		out := make([]ProfileID, len(profiles))
		copy(out, profiles)

		return out
	}

	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	now := tracker.now()
	available := make([]ProfileID, 0, len(profiles))
	earliestIdx := -1

	var earliestUntil time.Time

	for idx, profile := range profiles {
		until, reason, cooled := tracker.cooldownLocked(provider, profile, model, now)
		if reason == CooldownReasonSuspended {
			continue
		}

		if !cooled {
			available = append(available, profile)

			continue
		}

		if earliestIdx < 0 || until.Before(earliestUntil) {
			earliestIdx = idx
			earliestUntil = until
		}
	}

	if len(available) > 0 {
		return available
	}

	if earliestIdx < 0 {
		return nil
	}

	return []ProfileID{profiles[earliestIdx]}
}

func (tracker *CooldownTracker) cooldownLocked(
	provider ProviderKey,
	profile ProfileID,
	model string,
	now time.Time,
) (time.Time, CooldownReason, bool) {
	aKey := authCooldownKey{provider: provider, profile: profile}
	if _, ok := tracker.suspended[aKey]; ok {
		return time.Time{}, CooldownReasonSuspended, true
	}

	if authUntil, ok := tracker.auth[aKey]; ok {
		if authUntil.After(now) {
			return authUntil, CooldownReasonAuth, true
		}

		delete(tracker.auth, aKey)
	}

	qKey := quotaCooldownKey{
		provider: provider,
		profile:  profile,
		model:    strings.TrimSpace(model),
	}
	if quotaUntil, ok := tracker.quota[qKey]; ok {
		if quotaUntil.After(now) {
			return quotaUntil, CooldownReasonQuota, true
		}

		delete(tracker.quota, qKey)
	}

	return time.Time{}, "", false
}
