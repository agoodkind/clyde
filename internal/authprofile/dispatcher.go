package authprofile

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// TokenSource retrieves the active bearer token for one login profile.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// RefreshableTokenSource extends TokenSource with forced token rotation
// when an upstream provider rejects a cached token.
type RefreshableTokenSource interface {
	TokenSource
	ForceRefresh(ctx context.Context) (string, error)
}

// AccountIDSource extends TokenSource with account identity lookup for
// providers that attach an account identifier to outbound requests.
type AccountIDSource interface {
	TokenSource
	AccountID(ctx context.Context) (string, error)
}

// AccountTokenSource reads the token and account ID together.
type AccountTokenSource interface {
	TokenSource
	AccountToken(ctx context.Context) (string, string, error)
}

// TokenRejecter marks a bearer token that an upstream provider rejected.
type TokenRejecter interface {
	RejectToken(ctx context.Context, token string)
}

// UsageLimitRecorder records upstream usage-limit windows for a bearer token.
type UsageLimitRecorder interface {
	RecordUsageLimit(
		ctx context.Context,
		token string,
		blockedUntil time.Time,
		resets []time.Time,
	)
}

// TokenSourceFunc adapts a plain function to TokenSource.
type TokenSourceFunc func(ctx context.Context) (string, error)

// Token invokes the wrapped token lookup function.
//
// Callers use this adapter when a token source does not need separate
// forced-refresh behavior.
//
// Results:
//   - token: bearer token string returned by fn.
//   - error: error returned by fn.
func (fn TokenSourceFunc) Token(ctx context.Context) (string, error) {
	return fn(ctx)
}

// ProfileLoader constructs the TokenSource for one provider profile.
type ProfileLoader func(profile ProfileID) (TokenSource, error)

// ProviderNotExposedError reports that a custom adapter listener port
// omitted the requested provider from its configured login bindings.
type ProviderNotExposedError struct {
	Port     int
	Provider ProviderKey
}

// Error formats the unexposed provider diagnostic with port and provider.
//
// Callers surface this message through the adapter error boundary when a
// client targets an omitted provider on a custom listener port.
//
// Results:
//   - message: human-readable diagnostic naming the provider and port.
func (err *ProviderNotExposedError) Error() string {
	return fmt.Sprintf("provider %q is not exposed on adapter port %d", err.Provider, err.Port)
}

// Unwrap returns ErrProviderNotExposed for [errors.Is] checks.
//
// Error mappers match ErrProviderNotExposed without parsing message text.
//
// Results:
//   - target: ErrProviderNotExposed sentinel error.
func (*ProviderNotExposedError) Unwrap() error {
	return ErrProviderNotExposed
}

// DispatcherOptions configures per-provider profile loaders and custom
// listener port login bindings.
type DispatcherOptions struct {
	Loaders    map[ProviderKey]ProfileLoader
	PortLogins map[int]map[ProviderKey][]ProfileID
	Now        func() time.Time
}

type profileCacheKey struct {
	provider ProviderKey
	profile  ProfileID
}

// Dispatcher maps accepted adapter listener ports to per-provider login
// profiles and caches one TokenSource per (provider, profile) pair.
type Dispatcher struct {
	loaders    map[ProviderKey]ProfileLoader
	portLogins map[int]map[ProviderKey][]ProfileID
	cooldowns  *CooldownTracker
	mu         sync.Mutex
	sources    map[profileCacheKey]TokenSource
}

// NewDispatcher validates and copies loader and port-binding tables into a
// port-scoped auth dispatcher.
//
// Ports listed in PortLogins are restricted to their explicitly bound
// providers. Ports absent from PortLogins default every provider to
// DefaultProfile.
//
// Results:
//   - dispatcher: ready port-scoped auth dispatcher.
//   - error: validation error on invalid port, provider, profile, or loader.
func NewDispatcher(options DispatcherOptions) (*Dispatcher, error) {
	loaders := make(map[ProviderKey]ProfileLoader, len(options.Loaders))
	for provider, loader := range options.Loaders {
		parsedProvider, err := ParseProviderKey(provider.String())
		if err != nil {
			return nil, err
		}

		if loader == nil {
			return nil, ErrProviderLoaderMissing
		}

		loaders[parsedProvider] = loader
	}

	portLogins := make(map[int]map[ProviderKey][]ProfileID, len(options.PortLogins))
	for port, bindings := range options.PortLogins {
		if !isValidPort(port) {
			return nil, ErrInvalidPort
		}

		copiedBindings := make(map[ProviderKey][]ProfileID, len(bindings))
		for provider, profiles := range bindings {
			parsedProvider, err := ParseProviderKey(provider.String())
			if err != nil {
				return nil, err
			}

			if len(profiles) == 0 {
				return nil, ErrEmptyProfileList
			}

			parsedList := make([]ProfileID, 0, len(profiles))
			seen := make(map[ProfileID]bool, len(profiles))

			for _, profile := range profiles {
				parsedProfile, parseErr := ParseProfileID(profile.String())
				if parseErr != nil {
					return nil, parseErr
				}

				if seen[parsedProfile] {
					return nil, ErrDuplicateProfile
				}

				seen[parsedProfile] = true
				parsedList = append(parsedList, parsedProfile)
			}

			copiedBindings[parsedProvider] = parsedList
		}

		portLogins[port] = copiedBindings
	}

	return &Dispatcher{
		loaders:    loaders,
		portLogins: portLogins,
		cooldowns:  NewCooldownTracker(options.Now),
		mu:         sync.Mutex{},
		sources:    make(map[profileCacheKey]TokenSource),
	}, nil
}

// Cooldowns returns the shared in-memory cooldown tracker owned by dispatcher.
//
// Results:
//   - tracker: shared CooldownTracker, or nil when dispatcher is nil.
func (dispatcher *Dispatcher) Cooldowns() *CooldownTracker {
	if dispatcher == nil {
		return nil
	}

	return dispatcher.cooldowns
}

// AllowsProvider reports whether the listener port in ctx exposes provider.
//
// Unrestricted default ports and contexts without an ingress port allow
// every valid provider. Custom ports listed in PortLogins allow only their
// explicitly configured providers.
//
// Results:
//   - allowed: true when provider is exposed on the request's listener port.
func (dispatcher *Dispatcher) AllowsProvider(ctx context.Context, provider ProviderKey) bool {
	if dispatcher == nil {
		return false
	}

	parsedProvider, err := ParseProviderKey(provider.String())
	if err != nil {
		return false
	}

	port, hasPort := IngressPortFromContext(ctx)
	if !hasPort {
		return true
	}

	bindings, isCustom := dispatcher.portLogins[port]
	if !isCustom {
		return true
	}

	_, exposed := bindings[parsedProvider]

	return exposed
}

// ResolveProfiles returns the ordered login profiles for provider on the
// request's accepted listener port.
//
// Default ports and contexts without a port return [DefaultProfile]. Custom
// ports return a copy of their configured ordered profile list, or
// ProviderNotExposedError when provider is omitted.
//
// Results:
//   - profiles: ordered slice of ProfileIDs for the request.
//   - error: ErrInvalidProviderKey or *ProviderNotExposedError.
func (dispatcher *Dispatcher) ResolveProfiles(
	ctx context.Context,
	provider ProviderKey,
) ([]ProfileID, error) {
	if dispatcher == nil {
		return nil, ErrProviderLoaderMissing
	}

	parsedProvider, err := ParseProviderKey(provider.String())
	if err != nil {
		return nil, err
	}

	port, hasPort := IngressPortFromContext(ctx)
	if !hasPort {
		return []ProfileID{DefaultProfile}, nil
	}

	bindings, isCustom := dispatcher.portLogins[port]
	if !isCustom {
		return []ProfileID{DefaultProfile}, nil
	}

	profiles, exposed := bindings[parsedProvider]
	if !exposed || len(profiles) == 0 {
		return nil, &ProviderNotExposedError{
			Port:     port,
			Provider: parsedProvider,
		}
	}

	out := make([]ProfileID, len(profiles))
	copy(out, profiles)

	return out, nil
}

// ResolveProfile selects the active login profile for provider from the
// request's accepted listener port, honoring any per-attempt profile override
// set by WithProfileOverride.
//
// Default ports and contexts without a port return DefaultProfile. Custom
// ports return their first mapped profile or ProviderNotExposedError when
// omitted.
//
// Results:
//   - profile: resolved ProfileID for the request.
//   - error: ErrInvalidProviderKey or *ProviderNotExposedError.
func (dispatcher *Dispatcher) ResolveProfile(
	ctx context.Context,
	provider ProviderKey,
) (ProfileID, error) {
	profiles, err := dispatcher.ResolveProfiles(ctx, provider)
	if err != nil {
		return "", err
	}

	if override, ok := ProfileOverrideFromContext(ctx, provider); ok &&
		slices.Contains(profiles, override) {
		return override, nil
	}

	return profiles[0], nil
}

// ProviderAuth returns a port-scoped credential handle for one registered
// provider.
//
// Callers receive nil when no loader is registered for provider so disabled
// providers remain nil at adapter startup.
//
// Results:
//   - auth: *ScopedAuth satisfying Token and ForceRefresh, or nil.
func (dispatcher *Dispatcher) ProviderAuth(provider ProviderKey) *ScopedAuth {
	if dispatcher == nil {
		return nil
	}

	parsedProvider, err := ParseProviderKey(provider.String())
	if err != nil {
		return nil
	}

	if _, ok := dispatcher.loaders[parsedProvider]; !ok {
		return nil
	}

	return &ScopedAuth{
		dispatcher: dispatcher,
		provider:   parsedProvider,
	}
}

type cachedTokenSource struct {
	source TokenSource
}

func (dispatcher *Dispatcher) sourceForContext(
	ctx context.Context,
	provider ProviderKey,
) (cachedTokenSource, error) {
	profile, err := dispatcher.ResolveProfile(ctx, provider)
	if err != nil {
		return cachedTokenSource{source: nil}, err
	}

	loader, ok := dispatcher.loaders[provider]
	if !ok {
		return cachedTokenSource{source: nil}, ErrProviderLoaderMissing
	}

	key := profileCacheKey{
		provider: provider,
		profile:  profile,
	}

	dispatcher.mu.Lock()
	defer dispatcher.mu.Unlock()
	if cached, found := dispatcher.sources[key]; found {
		return cachedTokenSource{source: cached}, nil
	}

	source, err := loader(profile)
	if err != nil {
		return cachedTokenSource{source: nil}, err
	}

	if source == nil {
		return cachedTokenSource{source: nil}, ErrProviderLoaderMissing
	}

	dispatcher.sources[key] = source

	return cachedTokenSource{source: source}, nil
}

// ScopedAuth resolves and invokes one provider's per-port TokenSource.
//
// Its Token and ForceRefresh methods satisfy adapter provider auth
// interfaces without importing internal/adapter/provider.
type ScopedAuth struct {
	dispatcher *Dispatcher
	provider   ProviderKey
}

// Profile resolves the request's login without reading its credentials.
//
// Results:
//   - profile: the selected login, including a failover override.
//   - error: the listener does not expose this provider.
func (auth *ScopedAuth) Profile(ctx context.Context) (ProfileID, error) {
	if auth == nil {
		return "", ErrProviderLoaderMissing
	}

	return auth.dispatcher.ResolveProfile(ctx, auth.provider)
}

// Profiles returns the login profiles configured for the request's listener.
// The list includes fallback profiles from the listener configuration.
//
// Results:
//   - profiles: login profiles in their configured order.
//   - error: the provider has no loader or the listener omits the provider.
func (auth *ScopedAuth) Profiles(ctx context.Context) ([]ProfileID, error) {
	if auth == nil {
		return nil, ErrProviderLoaderMissing
	}

	return auth.dispatcher.ResolveProfiles(ctx, auth.provider)
}

// Token returns the bearer token for the request's resolved login profile.
//
// Custom listener ports that omit the provider fail with
// ProviderNotExposedError before loading credentials.
//
// Results:
//   - token: bearer access token from the profile's TokenSource.
//   - error: port exposure error, loader error, or token fetch error.
func (auth *ScopedAuth) Token(ctx context.Context) (string, error) {
	if auth == nil || auth.dispatcher == nil {
		return "", ErrProviderLoaderMissing
	}

	cached, err := auth.dispatcher.sourceForContext(ctx, auth.provider)
	if err != nil {
		return "", err
	}

	token, err := cached.source.Token(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"authprofile.dispatcher.token_failed",
			"provider",
			auth.provider.String(),
			"err",
			err,
		)

		return "", fmt.Errorf("fetch token for provider %s: %w", auth.provider, err)
	}

	return token, nil
}

// ForceRefresh rotates the bearer token for the request's resolved profile.
//
// When the underlying TokenSource does not implement RefreshableTokenSource,
// ForceRefresh falls back to Token.
//
// Results:
//   - token: refreshed bearer token string.
//   - error: port exposure error, loader error, or token refresh error.
func (auth *ScopedAuth) ForceRefresh(ctx context.Context) (string, error) {
	if auth == nil || auth.dispatcher == nil {
		return "", ErrProviderLoaderMissing
	}

	cached, err := auth.dispatcher.sourceForContext(ctx, auth.provider)
	if err != nil {
		return "", err
	}

	if refresher, ok := cached.source.(RefreshableTokenSource); ok {
		token, refreshErr := refresher.ForceRefresh(ctx)
		if refreshErr != nil {
			slog.WarnContext(
				ctx,
				"authprofile.dispatcher.refresh_failed",
				"provider",
				auth.provider.String(),
				"err",
				refreshErr,
			)

			return "", fmt.Errorf("refresh token for provider %s: %w", auth.provider, refreshErr)
		}

		return token, nil
	}

	token, err := cached.source.Token(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"authprofile.dispatcher.token_failed",
			"provider",
			auth.provider.String(),
			"err",
			err,
		)

		return "", fmt.Errorf("fetch token for provider %s: %w", auth.provider, err)
	}

	return token, nil
}

// AccountID returns the account identifier for the request's resolved profile.
//
// Custom listener ports that omit the provider fail with
// ProviderNotExposedError before loading credentials. Token sources that do
// not implement AccountIDSource return ErrAccountIDUnavailable.
//
// Results:
//   - accountID: account identity string from the profile's TokenSource.
//   - error: port exposure error, loader error, or account lookup error.
func (auth *ScopedAuth) AccountID(ctx context.Context) (string, error) {
	if auth == nil || auth.dispatcher == nil {
		return "", ErrProviderLoaderMissing
	}

	cached, err := auth.dispatcher.sourceForContext(ctx, auth.provider)
	if err != nil {
		return "", err
	}

	lookup, ok := cached.source.(AccountIDSource)
	if !ok {
		return "", ErrAccountIDUnavailable
	}

	accountID, err := lookup.AccountID(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"authprofile.dispatcher.account_id_failed",
			"provider",
			auth.provider.String(),
			"err",
			err,
		)

		return "", fmt.Errorf("fetch account ID for provider %s: %w", auth.provider, err)
	}

	return accountID, nil
}

// AccountToken reads both credentials from the profile for this listener.
//
// Results:
//   - token: access token for the selected account.
//   - accountID: account identity for this token.
//   - error: profile selection or credential failure.
func (auth *ScopedAuth) AccountToken(ctx context.Context) (string, string, error) {
	if auth == nil || auth.dispatcher == nil {
		return "", "", ErrProviderLoaderMissing
	}

	cached, err := auth.dispatcher.sourceForContext(ctx, auth.provider)
	if err != nil {
		return "", "", err
	}

	source, ok := cached.source.(AccountTokenSource)
	if !ok {
		return "", "", ErrAccountIDUnavailable
	}

	token, accountID, err := source.AccountToken(ctx)
	if err != nil {
		slog.WarnContext(
			ctx,
			"authprofile.dispatcher.account_token_failed",
			"provider",
			auth.provider,
		)

		return "", "", fmt.Errorf("read credentials for %s: %w", auth.provider, err)
	}

	return token, accountID, nil
}

// RejectToken forwards a rejected bearer token to the resolved profile's
// TokenSource when it implements TokenRejecter.
//
// Calls return silently when auth is nil, the listener omits the provider,
// or the resolved TokenSource does not implement TokenRejecter.
//
// Effects:
//   - Marks token as rejected on the profile's TokenSource so a subsequent
//     ForceRefresh can select an alternate credential.
func (auth *ScopedAuth) RejectToken(ctx context.Context, token string) {
	if auth == nil || auth.dispatcher == nil {
		return
	}

	cached, err := auth.dispatcher.sourceForContext(ctx, auth.provider)
	if err != nil {
		return
	}

	rejecter, ok := cached.source.(TokenRejecter)
	if !ok {
		return
	}

	rejecter.RejectToken(ctx, token)
}

// RecordUsageLimit forwards upstream usage-limit windows to the resolved
// profile's TokenSource when it implements UsageLimitRecorder.
//
// Calls return silently when auth is nil, the listener omits the provider,
// or the resolved TokenSource does not implement UsageLimitRecorder.
//
// Effects:
//   - Records blockedUntil and reset timestamps on the profile's TokenSource
//     so subsequent Token lookups skip the rate-limited credential.
func (auth *ScopedAuth) RecordUsageLimit(
	ctx context.Context,
	token string,
	blockedUntil time.Time,
	resets []time.Time,
) {
	if auth == nil || auth.dispatcher == nil {
		return
	}

	cached, err := auth.dispatcher.sourceForContext(ctx, auth.provider)
	if err != nil {
		return
	}

	recorder, ok := cached.source.(UsageLimitRecorder)
	if !ok {
		return
	}

	recorder.RecordUsageLimit(ctx, token, blockedUntil, resets)
}

var (
	_ TokenRejecter      = (*ScopedAuth)(nil)
	_ UsageLimitRecorder = (*ScopedAuth)(nil)
)
