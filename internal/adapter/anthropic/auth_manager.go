package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/config"
	"goodkind.io/clyde/internal/providers/claude/oauthcredentials"
)

const (
	authRefreshSafetyWindow = 30 * time.Second
	claudeConfigDirEnv      = "CLAUDE_CONFIG_DIR"
)

// AuthManager reads the operator's normal Claude login credentials. On macOS
// it reads the Claude Code keychain items, and on other platforms it reads the
// `.credentials.json` file under the Claude credentials directory.
type AuthManager struct {
	mu                sync.Mutex
	cached            *oauthcredentials.Tokens
	snapshot          authCredentialSnapshot
	credentialsDir    string
	credentialsFile   string
	configDirEnv      string
	profile           authprofile.ProfileID
	oauthCfg          config.AdapterOAuth
	platform          string
	now               func() time.Time
	httpClient        *http.Client
	refreshURL        string
	lockPath          string
	lastRejectedToken string
	unsaved           *unsavedProfileRefresh
	statesMu          sync.Mutex
	states            map[string]loginState
	keychainRunner    oauthcredentials.KeychainCommandRunner
	currentUsername   func() string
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
// provider. When credentialsDir is empty, it honors CLAUDE_CONFIG_DIR if set
// and otherwise defaults to `$HOME/.claude`.
func NewAuthManager(oauthCfg config.AdapterOAuth, credentialsDir string) *AuthManager {
	configDirEnv := ""
	if credentialsDir == "" {
		configDirEnv = strings.TrimSpace(os.Getenv(claudeConfigDirEnv))
		if home, err := os.UserHomeDir(); err == nil {
			credentialsDir = oauthcredentials.ResolveDirectory(home, configDirEnv)
		}
	}

	return &AuthManager{
		mu:                sync.Mutex{},
		cached:            nil,
		snapshot:          emptyAuthCredentialSnapshot(),
		credentialsDir:    credentialsDir,
		credentialsFile:   "",
		configDirEnv:      configDirEnv,
		profile:           authprofile.DefaultProfile,
		oauthCfg:          oauthCfg,
		platform:          runtime.GOOS,
		now:               time.Now,
		httpClient:        nil,
		refreshURL:        "",
		lockPath:          "",
		lastRejectedToken: "",
		unsaved:           nil,
		statesMu:          sync.Mutex{},
		states:            make(map[string]loginState),
		keychainRunner:    nil,
		currentUsername:   nil,
	}
}

// NewProfileAuthManager builds a Claude auth manager bound to one named login
// profile. The default profile delegates to NewAuthManager so Keychain and
// ~/.claude/.credentials.json lookup stay unchanged. Named profiles read only
// <stateDir>/auth/anthropic/profiles/<profile>.json without falling back to
// macOS Keychain or default Claude accounts.
//
// Results:
//   - manager: AuthManager bound to the validated profile.
//   - error: invalid profile ID, empty state directory, or path error.
func NewProfileAuthManager(
	oauthCfg config.AdapterOAuth,
	stateDir string,
	profile authprofile.ProfileID,
) (*AuthManager, error) {
	parsed, err := authprofile.ParseProfileID(profile.String())
	if err != nil {
		slog.Warn(
			"adapter.claude.auth.profile_invalid",
			"concern",
			"adapter.providers.anthropic.oauth",
			"profile",
			profile.String(),
			"err",
			err,
		)

		return nil, fmt.Errorf("validate Anthropic profile ID: %w", err)
	}

	if parsed == authprofile.DefaultProfile {
		return NewAuthManager(oauthCfg, ""), nil
	}

	targetPath, err := oauthcredentials.ProfilePath(stateDir, parsed)
	if err != nil {
		slog.Warn(
			"adapter.claude.auth.profile_path_failed",
			"concern",
			"adapter.providers.anthropic.oauth",
			"profile",
			parsed.String(),
			"err",
			err,
		)

		return nil, fmt.Errorf("resolve Anthropic profile path: %w", err)
	}

	return &AuthManager{
		mu:              sync.Mutex{},
		cached:          nil,
		snapshot:        emptyAuthCredentialSnapshot(),
		credentialsDir:  "",
		credentialsFile: targetPath,
		configDirEnv:    "",
		profile:         parsed,
		oauthCfg:        oauthCfg,
		platform:        runtime.GOOS,
		now:             time.Now,
		httpClient: &http.Client{
			Transport:     nil,
			CheckRedirect: nil,
			Jar:           nil,
			Timeout:       oauthRefreshHTTPTimeout,
		},
		refreshURL:        resolveOAuthRefreshEndpoint(),
		lockPath:          targetPath + ".lock",
		lastRejectedToken: "",
		unsaved:           nil,
		statesMu:          sync.Mutex{},
		states:            make(map[string]loginState),
		keychainRunner:    nil,
		currentUsername:   nil,
	}, nil
}

// CredentialStatus summarizes non-secret metadata for the active Claude
// credential selected by an AuthManager.
type CredentialStatus struct {
	Source              string
	ExpiresAt           time.Time
	HasRefreshToken     bool
	SubscriptionType    string
	RateLimitTier       string
	AccessTokenPresent  bool
	Expired             bool
	CredentialsFilePath string
}

// Inspect reads the manager's configured credential store and returns
// non-secret status metadata without modifying cached token state.
//
// Results:
//   - status: non-secret metadata for the selected credential.
//   - found: true when a credential with an access token was present.
//   - error: credential lookup error when no usable credential exists.
func (m *AuthManager) Inspect(ctx context.Context) (CredentialStatus, bool, error) {
	status := CredentialStatus{
		Source:              "",
		ExpiresAt:           time.Time{},
		HasRefreshToken:     false,
		SubscriptionType:    "",
		RateLimitTier:       "",
		AccessTokenPresent:  false,
		Expired:             false,
		CredentialsFilePath: m.credentialsFile,
	}

	results := oauthcredentials.ReadCandidates(ctx, m.readOptions())
	selected, err := selectAuthCredential(
		results,
		loginSelection{states: map[string]loginState{}, now: m.now()},
		true,
		m.profile,
	)
	if err != nil {
		return status, false, err
	}

	status.Source = selected.Label
	if m.profile != authprofile.DefaultProfile && m.profile != "" {
		status.Source = "clyde:" + m.profile.String()
	}

	status.AccessTokenPresent = selected.Metadata.AccessTokenPresent
	status.HasRefreshToken = selected.Metadata.RefreshTokenPresent
	status.Expired = tokenExpired(selected.Tokens, m.now().Add(authRefreshSafetyWindow))
	status.SubscriptionType = selected.Tokens.SubscriptionType
	status.RateLimitTier = selected.Tokens.RateLimitTier
	if selected.Tokens.ExpiresAt != 0 {
		status.ExpiresAt = time.UnixMilli(selected.Tokens.ExpiresAt).UTC()
	}

	return status, true, nil
}

// AccountID returns the Anthropic account UUID for the manager's profile.
//
// For the default profile, it reads oauthAccount.accountUuid from Claude's
// config file. For a named profile, it reads accountUuid from the profile's
// own credential document and never falls back to ~/.claude.json or
// CLAUDE_CONFIG_DIR/.claude.json.
func (m *AuthManager) AccountID(ctx context.Context) (string, error) {
	if m == nil {
		return "", nil
	}

	if m.profile == "" || m.profile == authprofile.DefaultProfile {
		return AccountUUIDFromClaudeConfig()
	}

	if strings.TrimSpace(m.credentialsFile) == "" {
		return "", nil
	}

	raw, err := os.ReadFile(m.credentialsFile)
	if err != nil {
		slog.WarnContext(
			ctx,
			"adapter.claude.auth.profile_account_id_read_failed",
			"concern",
			"adapter.providers.anthropic.oauth",
			"component",
			"adapter",
			"subcomponent",
			"anthropic_auth",
			"profile",
			m.profile.String(),
			"err",
			err,
		)

		return "", fmt.Errorf("read Anthropic profile %s credentials: %w", m.profile, err)
	}

	var doc oauthcredentials.Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		slog.WarnContext(
			ctx,
			"adapter.claude.auth.profile_account_id_parse_failed",
			"concern",
			"adapter.providers.anthropic.oauth",
			"component",
			"adapter",
			"subcomponent",
			"anthropic_auth",
			"profile",
			m.profile.String(),
			"err",
			err,
		)

		return "", fmt.Errorf("parse Anthropic profile %s credentials: %w", m.profile, err)
	}

	return strings.TrimSpace(doc.AccountUUID), nil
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
		if m.canRefreshNamedProfile() && strings.TrimSpace(selected.Tokens.RefreshToken) != "" {
			return m.refreshNamedProfileLocked(ctx, "")
		}

		m.cached = nil
		m.snapshot = emptyAuthCredentialSnapshot()
		m.unsaved = nil

		return "", &AuthCredentialError{
			Message: expiredCredentialMessage(m.profile),
			Summary: authResultsSummary(selected.Results),
		}
	}

	return selected.Tokens.AccessToken, nil
}

// RejectToken marks a login that Anthropic answered with a 401.
func (m *AuthManager) RejectToken(ctx context.Context, token string) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.lastRejectedToken = trimmed
	m.updateState(trimmed, func(state *loginState) { state.rejected = true })

	if m.cached != nil && m.cached.AccessToken == trimmed {
		m.logCacheInvalidated(ctx, "login_rejected", nil, nil)
		m.cached = nil
		m.snapshot = emptyAuthCredentialSnapshot()
	}

	if m.unsaved != nil && m.unsaved.tokens != nil && m.unsaved.tokens.AccessToken == trimmed {
		if strings.TrimSpace(m.unsaved.tokens.RefreshToken) != "" {
			m.unsaved.tokens.AccessToken = ""
		} else {
			m.unsaved = nil
		}
	}
}

// ForceRefresh clears the cache and refreshes credentials. For Clyde-owned
// named profiles, it coordinates on a cross-process file lock, adopts any fresh
// on-disk token written by a peer, and otherwise exchanges the refresh token.
// For the default profile, it only re-reads Claude's local credential store and
// never mutates Keychain or `.credentials.json`.
func (m *AuthManager) ForceRefresh(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	rejectedToken := m.lastRejectedToken
	if rejectedToken == "" && m.cached != nil {
		rejectedToken = m.cached.AccessToken
	}

	if rejectedToken == "" && m.unsaved != nil && m.unsaved.tokens != nil {
		rejectedToken = m.unsaved.tokens.AccessToken
	}

	m.cached = nil
	m.snapshot = emptyAuthCredentialSnapshot()

	if m.canRefreshNamedProfile() {
		return m.refreshNamedProfileLocked(ctx, rejectedToken)
	}

	m.unsaved = nil

	selected, err := m.selectFromStore(ctx, false)
	if err != nil {
		return "", err
	}

	if tokenExpired(selected.Tokens, m.now().Add(authRefreshSafetyWindow)) {
		return "", &AuthCredentialError{
			Message: expiredCredentialMessage(m.profile),
			Summary: authResultsSummary(selected.Results),
		}
	}

	return selected.Tokens.AccessToken, nil
}

// RecordUsageLimit records upstream usage-limit windows for one login token.
func (m *AuthManager) RecordUsageLimit(
	_ context.Context,
	token string,
	blockedUntil time.Time,
	resets []time.Time,
) {
	usage := loginUsage{
		resets:       [len(usageResetHeaders)]time.Time{},
		blockedUntil: blockedUntil,
	}
	copy(usage.resets[:], resets)
	m.recordLoginUsage(token, usage)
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
	if m.unsaved != nil {
		if m.unsavedProfileFileUnchanged() {
			return &selectedAuthCredential{
				Source: oauthcredentials.SourceFile,
				Label:  string(oauthcredentials.SourceFile),
				Tokens: m.unsaved.tokens.Clone(),
				Metadata: oauthcredentials.NewMetadata(
					m.unsaved.tokens,
					m.now(),
					m.unsaved.fileStat.mtime,
				),
				Results: nil,
			}, nil
		}

		m.unsaved = nil
	}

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
	authLog().DebugContext(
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

	return selectAuthCredential(results, selection, allowExcluded, m.profile)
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
		if m.configDirEnv != "" {
			home, _ := os.UserHomeDir()
			keychainService = oauthcredentials.KeychainServiceForConfigDir(
				keychainService,
				home,
				m.configDirEnv,
			)
		}
	}

	return oauthcredentials.ReadOptions{
		CredentialsDir:  m.credentialsDir,
		CredentialsFile: m.credentialsFile,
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
	m.unsaved = nil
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
	m.unsaved = nil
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
	profile authprofile.ProfileID,
) (*selectedAuthCredential, error) {
	selected := bestAuthCandidate(results, selection, false)
	fallback := bestAuthCandidate(results, selection, true)
	if selected == nil && allowExcluded {
		selected = fallback
	}

	if selected == nil {
		message := missingCredentialMessage(profile)
		if fallback != nil {
			message = rejectedCredentialMessage(profile)
		} else if hasInsufficientScopeCandidate(results) {
			message = insufficientScopeMessage(profile)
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

func missingCredentialMessage(profile authprofile.ProfileID) string {
	if profile == "" || profile == authprofile.DefaultProfile {
		return "no usable Claude login credentials found; run `claude auth login`"
	}

	return fmt.Sprintf(
		"no usable Claude login credentials found for profile %q; "+
			"import one with `clyde auth anthropic import --profile %s`",
		profile,
		profile,
	)
}

func rejectedCredentialMessage(profile authprofile.ProfileID) string {
	if profile == "" || profile == authprofile.DefaultProfile {
		return "Anthropic rejected every Claude login; run `claude auth login`"
	}

	return fmt.Sprintf(
		"Anthropic rejected the Claude login for profile %q; "+
			"import refreshed credentials with `clyde auth anthropic import --profile %s`",
		profile,
		profile,
	)
}

func expiredCredentialMessage(profile authprofile.ProfileID) string {
	if profile == "" || profile == authprofile.DefaultProfile {
		return "Claude login access token is expired; run `claude auth login`"
	}

	return fmt.Sprintf(
		"Claude login access token is expired for profile %q; "+
			"import refreshed credentials with `clyde auth anthropic import --profile %s`",
		profile,
		profile,
	)
}

func hasInsufficientScopeCandidate(results []oauthcredentials.ReadResult) bool {
	for i := range results {
		candidate := &results[i]
		if candidate.Err == nil && candidate.Tokens != nil &&
			candidate.Metadata.AccessTokenPresent && !candidate.Metadata.HasInferenceScope {
			return true
		}
	}

	return false
}

func insufficientScopeMessage(profile authprofile.ProfileID) string {
	if profile == "" || profile == authprofile.DefaultProfile {
		return fmt.Sprintf(
			"oauth_scope_insufficient: Claude OAuth token is missing required scope %q; "+
				"run `claude auth login`",
			oauthcredentials.InferenceScope,
		)
	}

	return fmt.Sprintf(
		"oauth_scope_insufficient: Claude OAuth token for profile %q is missing required scope %q; "+
			"import credentials with `clyde auth anthropic import --profile %s`",
		profile,
		oauthcredentials.InferenceScope,
		profile,
	)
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
		candidate.Metadata.AccessTokenPresent && candidate.Metadata.HasInferenceScope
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
				"%s:present=%t:access=%t:refresh=%t:expired=%t:inference_scope=%t:fingerprint=%s:error=%s",
				result.Label(),
				result.Present,
				result.Metadata.AccessTokenPresent,
				result.Metadata.RefreshTokenPresent,
				result.Metadata.Expired,
				result.Metadata.HasInferenceScope,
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
	_ OAuthRefresher                 = (*AuthManager)(nil)
	_ adapterprovider.AuthRefresher  = (*AuthManager)(nil)
	_ authprofile.AccountIDSource    = (*AuthManager)(nil)
	_ authprofile.TokenRejecter      = (*AuthManager)(nil)
	_ authprofile.UsageLimitRecorder = (*AuthManager)(nil)
)
