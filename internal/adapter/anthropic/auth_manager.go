package anthropic

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/providers/claude/oauthcredentials"
)

const authRefreshSafetyWindow = 30 * time.Second

// AuthManager reads the operator's normal Claude login credentials. On macOS
// it reads the Claude Code keychain items, and on other platforms it reads the
// `.credentials.json` file under the Claude credentials directory.
type AuthManager struct {
	mu              sync.Mutex
	cached          *oauthcredentials.Tokens
	snapshot        authCredentialSnapshot
	credentialsDir  string
	oauthCfg        config.AdapterOAuth
	platform        string
	now             func() time.Time
	statesMu        sync.Mutex
	states          map[string]loginState
	keychainRunner  oauthcredentials.KeychainCommandRunner
	currentUsername func() string
}

type authCredentialSnapshot struct {
	Source              oauthcredentials.Source
	Label               string
	Fingerprint         string
	ExpiresAt           int64
	RefreshTokenPresent bool
	FileMtime           int64
}

type selectedAuthCredential struct {
	Source   oauthcredentials.Source
	Label    string
	Tokens   *oauthcredentials.Tokens
	Metadata oauthcredentials.Metadata
	Results  []oauthcredentials.ReadResult
}

// AuthCredentialError reports an unusable local Claude login credential set.
type AuthCredentialError struct {
	Message string
	Summary []string
}

// Error returns the safe credential error message.
func (e *AuthCredentialError) Error() string {
	if e == nil {
		return ""
	}

	if len(e.Summary) == 0 {
		return e.Message
	}

	return e.Message + ": " + strings.Join(e.Summary, "; ")
}

// NewAuthManager builds the Claude auth manager used by the Anthropic adapter
// provider. credentialsDir defaults to `$HOME/.claude` when empty.
func NewAuthManager(oauthCfg config.AdapterOAuth, credentialsDir string) *AuthManager {
	if credentialsDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			credentialsDir = filepath.Join(home, ".claude")
		}
	}

	return &AuthManager{
		mu:              sync.Mutex{},
		cached:          nil,
		snapshot:        emptyAuthCredentialSnapshot(),
		credentialsDir:  credentialsDir,
		oauthCfg:        oauthCfg,
		platform:        runtime.GOOS,
		now:             time.Now,
		statesMu:        sync.Mutex{},
		states:          make(map[string]loginState),
		keychainRunner:  nil,
		currentUsername: nil,
	}
}

// Token returns the current Claude access token from the authoritative local
// credential store. It re-reads the store before serving a cached token, and
// it picks up a manual `claude auth login` without restarting Clyde.
func (m *AuthManager) Token(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	selected, err := m.selectedCredential(ctx)
	if err != nil {
		return "", err
	}

	if tokenExpired(selected.Tokens, m.now().Add(authRefreshSafetyWindow)) {
		m.cached = nil
		m.snapshot = emptyAuthCredentialSnapshot()

		return "", &AuthCredentialError{
			Message: "Claude login access token is expired; run `claude auth login`",
			Summary: authResultsSummary(selected.Results),
		}
	}

	return selected.Tokens.AccessToken, nil
}

// RejectToken marks a login that Anthropic answered with a 401.
func (m *AuthManager) RejectToken(ctx context.Context, token string) {
	if token == "" {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.updateState(token, func(state *loginState) { state.rejected = true })

	if m.cached != nil && m.cached.AccessToken == token {
		m.logCacheInvalidated(ctx, "login_rejected", nil, nil)
		m.cached = nil
		m.snapshot = emptyAuthCredentialSnapshot()
	}
}

// ForceRefresh clears the cache and re-reads the normal Claude credential
// store. The caller compares the returned token with the rejected token and
// skips the retry when manual login has not changed the credential yet.
func (m *AuthManager) ForceRefresh(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.cached = nil
	m.snapshot = emptyAuthCredentialSnapshot()
	selected, err := m.selectFromStore(ctx, false)
	if err != nil {
		return "", err
	}

	if tokenExpired(selected.Tokens, m.now().Add(authRefreshSafetyWindow)) {
		return "", &AuthCredentialError{
			Message: "Claude login access token is expired; run `claude auth login`",
			Summary: authResultsSummary(selected.Results),
		}
	}

	return selected.Tokens.AccessToken, nil
}

func (m *AuthManager) recordLoginUsage(token string, usage loginUsage) {
	if token == "" {
		return
	}

	m.updateState(
		token,
		func(state *loginState) {
			state.usage = usage
			state.hasUsage = true
		},
	)
}

func (m *AuthManager) updateState(token string, update func(*loginState)) {
	m.statesMu.Lock()
	defer m.statesMu.Unlock()

	state := m.states[token]
	update(&state)
	m.states[token] = state
}

func (m *AuthManager) selectedCredential(ctx context.Context) (*selectedAuthCredential, error) {
	if m.cached == nil {
		return m.selectFromStore(ctx, true)
	}

	current, err := m.readSelectedCredential(ctx, true)
	if err != nil {
		m.invalidateCache(ctx, err)
		return nil, err
	}

	if reason := m.cacheInvalidationReason(current); reason != "" {
		m.logCacheInvalidated(ctx, reason, current, nil)
		m.cacheSelectedCredential(current)

		return current, nil
	}

	if tokenExpired(m.cached, m.now().Add(authRefreshSafetyWindow)) {
		return current, nil
	}

	return &selectedAuthCredential{
		Source:   m.snapshot.Source,
		Label:    m.snapshot.Label,
		Tokens:   m.cached.Clone(),
		Metadata: oauthcredentials.NewMetadata(m.cached, m.now(), m.snapshot.FileMtime),
		Results:  current.Results,
	}, nil
}

func (m *AuthManager) selectFromStore(
	ctx context.Context,
	allowExcluded bool,
) (*selectedAuthCredential, error) {
	selected, err := m.readSelectedCredential(ctx, allowExcluded)
	if err != nil {
		return nil, err
	}

	m.cacheSelectedCredential(selected)
	authLog().InfoContext(
		ctx,
		"adapter.claude.auth.credentials_selected",
		"concern",
		"adapter.providers.anthropic.oauth",
		"component",
		"adapter",
		"subcomponent",
		"anthropic_auth",
		"store_kind",
		selected.Source,
		"store_label",
		selected.Label,
		"expires_at_ms",
		selected.Metadata.ExpiresAt,
		"fingerprint",
		selected.Metadata.Fingerprint,
		"access_token_present",
		selected.Metadata.AccessTokenPresent,
		"refresh_token_present",
		selected.Metadata.RefreshTokenPresent,
		"store_kind_summaries",
		authResultsSummary(selected.Results),
	)

	return selected, nil
}

func (m *AuthManager) readSelectedCredential(
	ctx context.Context,
	allowExcluded bool,
) (*selectedAuthCredential, error) {
	results := oauthcredentials.ReadCandidates(ctx, m.readOptions())
	selection := loginSelection{states: m.currentStates(results), now: m.now()}

	return selectAuthCredential(results, selection, allowExcluded)
}

func (m *AuthManager) currentStates(
	results []oauthcredentials.ReadResult,
) map[string]loginState {
	present := make(map[string]bool, len(results))
	for _, result := range results {
		if result.Tokens != nil {
			present[result.Tokens.AccessToken] = true
		}
	}

	m.statesMu.Lock()
	defer m.statesMu.Unlock()

	maps.DeleteFunc(m.states, func(token string, _ loginState) bool { return !present[token] })

	return maps.Clone(m.states)
}

func (m *AuthManager) readOptions() oauthcredentials.ReadOptions {
	keychainService := strings.TrimSpace(m.oauthCfg.KeychainService)
	if keychainService == "" {
		keychainService = oauthcredentials.DefaultKeychainService
	}

	return oauthcredentials.ReadOptions{
		CredentialsDir:  m.credentialsDir,
		KeychainService: keychainService,
		Platform:        m.platform,
		Now:             m.now(),
		KeychainRunner:  m.keychainRunner,
		CurrentUsername: m.currentUsername,
	}
}

func (m *AuthManager) cacheInvalidationReason(current *selectedAuthCredential) string {
	if current == nil || current.Tokens == nil {
		return "authoritative_store_missing"
	}

	if current.Metadata.Fingerprint != m.snapshot.Fingerprint &&
		fingerprintPresent(current.Results, m.snapshot.Fingerprint) {
		return "login_ranking_changed"
	}

	if m.snapshot.Label != current.Label {
		return "authoritative_store_source_changed"
	}

	if m.snapshot.Fingerprint != "" && current.Metadata.Fingerprint != m.snapshot.Fingerprint {
		return "authoritative_store_fingerprint_changed"
	}

	if current.Source == oauthcredentials.SourceFile &&
		m.snapshot.FileMtime != 0 &&
		current.Metadata.FileMtime != 0 &&
		current.Metadata.FileMtime != m.snapshot.FileMtime {
		return "authoritative_store_rewritten"
	}

	if m.cached.RefreshToken == "" && current.Tokens.RefreshToken != "" {
		return "cached_token_missing_refresh_token"
	}

	return ""
}

func fingerprintPresent(results []oauthcredentials.ReadResult, fingerprint string) bool {
	for _, result := range results {
		if fingerprint != "" && result.Metadata.Fingerprint == fingerprint {
			return true
		}
	}

	return false
}

func (m *AuthManager) invalidateCache(ctx context.Context, err error) {
	if m.cached == nil {
		return
	}

	m.cached = nil
	m.snapshot = emptyAuthCredentialSnapshot()
	m.logCacheInvalidated(ctx, "authoritative_store_unreadable", nil, err)
}

func (m *AuthManager) logCacheInvalidated(
	ctx context.Context,
	reason string,
	current *selectedAuthCredential,
	cause error,
) {
	storeKind := m.snapshot.Source
	storeLabel := m.snapshot.Label
	expiresAt := int64(0)
	fingerprint := ""
	accessTokenPresent := false
	refreshTokenPresent := false
	results := []oauthcredentials.ReadResult(nil)
	if current != nil {
		storeKind = current.Source
		storeLabel = current.Label
		expiresAt = current.Metadata.ExpiresAt
		fingerprint = current.Metadata.Fingerprint
		accessTokenPresent = current.Metadata.AccessTokenPresent
		refreshTokenPresent = current.Metadata.RefreshTokenPresent
		results = current.Results
	}

	attrs := []slog.Attr{
		slog.String("component", "adapter"),
		slog.String("subcomponent", "anthropic_auth"),
		slog.String("reason", reason),
		slog.String("store_kind", string(storeKind)),
		slog.String("store_label", storeLabel),
		slog.String("previous_store_kind", string(m.snapshot.Source)),
		slog.String("previous_store_label", m.snapshot.Label),
		slog.String("previous_fingerprint", m.snapshot.Fingerprint),
		slog.Int64("expires_at_ms", expiresAt),
		slog.String("fingerprint", fingerprint),
		slog.Bool("access_token_present", accessTokenPresent),
		slog.Bool("refresh_token_present", refreshTokenPresent),
		slog.Any("store_kind_summaries", authResultsSummary(results)),
	}
	if cause != nil {
		attrs = append(attrs, slog.String("err", cause.Error()))
	}

	authLog().LogAttrs(
		ctx,
		slog.LevelInfo,
		"adapter.claude.auth.cache_invalidated",
		append(
			[]slog.Attr{slog.String("concern", "adapter.providers.anthropic.oauth")},
			attrs...,
		)...,
	)
}

func (m *AuthManager) cacheSelectedCredential(selected *selectedAuthCredential) {
	m.cached = selected.Tokens.Clone()
	m.snapshot = authCredentialSnapshot{
		Source:              selected.Source,
		Label:               selected.Label,
		Fingerprint:         selected.Metadata.Fingerprint,
		ExpiresAt:           selected.Metadata.ExpiresAt,
		RefreshTokenPresent: selected.Metadata.RefreshTokenPresent,
		FileMtime:           selected.Metadata.FileMtime,
	}
}

func emptyAuthCredentialSnapshot() authCredentialSnapshot {
	return authCredentialSnapshot{
		Source:              "",
		Label:               "",
		Fingerprint:         "",
		ExpiresAt:           0,
		RefreshTokenPresent: false,
		FileMtime:           0,
	}
}

type loginState struct {
	rejected bool
	usage    loginUsage
	hasUsage bool
}

type loginSelection struct {
	states map[string]loginState
	now    time.Time
}

func (s loginSelection) excluded(candidate *oauthcredentials.ReadResult) bool {
	state := s.states[candidate.Tokens.AccessToken]
	return state.rejected || state.usage.blocked(s.now)
}

func selectAuthCredential(
	results []oauthcredentials.ReadResult,
	selection loginSelection,
	allowExcluded bool,
) (*selectedAuthCredential, error) {
	selected := bestAuthCandidate(results, selection, false)
	fallback := bestAuthCandidate(results, selection, true)
	if selected == nil && allowExcluded {
		selected = fallback
	}

	if selected == nil {
		message := "no usable Claude login credentials found; run `claude auth login`"
		if fallback != nil {
			message = "Anthropic rejected every Claude login; run `claude auth login`"
		}

		return nil, &AuthCredentialError{
			Message: message,
			Summary: authResultsSummary(results),
		}
	}

	return &selectedAuthCredential{
		Source:   selected.Source,
		Label:    selected.Label(),
		Tokens:   selected.Tokens.Clone(),
		Metadata: selected.Metadata,
		Results:  append([]oauthcredentials.ReadResult(nil), results...),
	}, nil
}

func bestAuthCandidate(
	results []oauthcredentials.ReadResult,
	selection loginSelection,
	includeExcluded bool,
) *oauthcredentials.ReadResult {
	var selected *oauthcredentials.ReadResult

	for i := range results {
		candidate := &results[i]
		if !authCandidateUsable(candidate) {
			continue
		}

		if !includeExcluded && selection.excluded(candidate) {
			continue
		}

		if selected == nil || authCandidateBetter(candidate, selected, selection) {
			selected = candidate
		}
	}

	return selected
}

func authCandidateUsable(candidate *oauthcredentials.ReadResult) bool {
	return candidate != nil && candidate.Err == nil && candidate.Tokens != nil &&
		candidate.Metadata.AccessTokenPresent
}

func authCandidateBetter(
	candidate *oauthcredentials.ReadResult,
	selected *oauthcredentials.ReadResult,
	selection loginSelection,
) bool {
	if candidate.Metadata.Expired != selected.Metadata.Expired {
		return !candidate.Metadata.Expired
	}

	if better, decided := soonerUsageReset(candidate, selected, selection); decided {
		return better
	}

	if candidate.Metadata.RefreshTokenPresent != selected.Metadata.RefreshTokenPresent {
		return candidate.Metadata.RefreshTokenPresent
	}

	if candidate.Source != selected.Source {
		return candidate.Source == oauthcredentials.SourceKeychain
	}

	return candidate.Metadata.ExpiresAt > selected.Metadata.ExpiresAt
}

func soonerUsageReset(
	candidate *oauthcredentials.ReadResult,
	selected *oauthcredentials.ReadResult,
	selection loginSelection,
) (bool, bool) {
	candidateState := selection.states[candidate.Tokens.AccessToken]
	selectedState := selection.states[selected.Tokens.AccessToken]
	if candidateState.hasUsage != selectedState.hasUsage {
		return candidateState.hasUsage, true
	}

	candidateReset := candidateState.usage.nextReset(selection.now)
	selectedReset := selectedState.usage.nextReset(selection.now)
	if candidateReset.Equal(selectedReset) {
		return false, false
	}

	return earliestReset(candidateReset, selectedReset).Equal(candidateReset), true
}

func authResultsSummary(results []oauthcredentials.ReadResult) []string {
	values := make([]string, 0, len(results))
	for _, result := range results {
		parseError := ""
		if result.Err != nil {
			parseError = result.Err.Error()
		}

		values = append(
			values,
			fmt.Sprintf(
				"%s:present=%t:access=%t:refresh=%t:expired=%t:fingerprint=%s:error=%s",
				result.Label(),
				result.Present,
				result.Metadata.AccessTokenPresent,
				result.Metadata.RefreshTokenPresent,
				result.Metadata.Expired,
				result.Metadata.Fingerprint,
				parseError,
			),
		)
	}

	return values
}

func tokenExpired(tokens *oauthcredentials.Tokens, now time.Time) bool {
	if tokens == nil || tokens.AccessToken == "" {
		return true
	}

	if tokens.ExpiresAt == 0 {
		return false
	}

	return !now.Before(time.UnixMilli(tokens.ExpiresAt))
}

func authLog() *slog.Logger {
	return anthropicRequestLog.Logger()
}

var (
	_ OAuthRefresher                = (*AuthManager)(nil)
	_ adapterprovider.AuthRefresher = (*AuthManager)(nil)
	_ TokenRejecter                 = (*AuthManager)(nil)
	_ usageRecorder                 = (*AuthManager)(nil)
)
