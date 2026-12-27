package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"

	"goodkind.io/clyde/internal/authprofile"
	"goodkind.io/clyde/internal/providers/claude/oauthcredentials"
)

const (
	// DefaultOAuthRefreshEndpoint is the Anthropic OAuth token refresh
	// endpoint.
	DefaultOAuthRefreshEndpoint = "https://platform.claude.com/v1/oauth/token"

	// DefaultOAuthClientID is the public OAuth client identifier used for
	// Anthropic OAuth token refresh requests. It is public, not a secret.
	DefaultOAuthClientID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e" //gitleaks:allow

	// OAuthRefreshEndpointEnvVar overrides DefaultOAuthRefreshEndpoint for
	// local testing or proxy routing.
	OAuthRefreshEndpointEnvVar = "CLYDE_ANTHROPIC_REFRESH_ENDPOINT"

	disableAuthRefreshLockEnvVar = "CLAUDE_CODE_DISABLE_AUTH_REFRESH_LOCK"

	oauthRefreshLockTimeout      = 10 * time.Second
	oauthRefreshLockPoll         = 200 * time.Millisecond
	oauthRefreshHTTPTimeout      = 30 * time.Second
	oauthRefreshBodySnippetLimit = 400
)

var (
	errAuthRefreshLockTimeout         = errors.New("acquire anthropic auth lock: timed out")
	errOAuthRefreshMissingAccessToken = errors.New("oauth refresh response omitted access_token")
)

type oauthRefreshErrorCode string

const (
	oauthErrInvalidGrant       oauthRefreshErrorCode = "invalid_grant"
	oauthErrUnauthorizedClient oauthRefreshErrorCode = "unauthorized_client"
	oauthErrInvalidClient      oauthRefreshErrorCode = "invalid_client"
)

// AuthRefreshError reports a failure refreshing a Clyde-owned named Anthropic
// OAuth profile.
//
// Permanent failures require operator intervention (such as a revoked or
// expired refresh token), while transient failures indicate a network or
// upstream error that may succeed on retry.
//
// Callers inspect failure permanence with IsPermanentRefreshFailure:
//
//	if IsPermanentRefreshFailure(err) {
//	    // Stop retrying and surface re-authentication guidance.
//	}
type AuthRefreshError struct {
	Permanent bool
	Status    int
	Code      string
	Body      string
	Cause     error
}

// Error returns a formatted refresh failure description without raw secrets.
//
// The message identifies whether the failure is permanent or transient and
// includes the HTTP status, OAuth error code, and a truncated response body
// or underlying cause string.
//
// Example output:
//
//	"anthropic token refresh permanent failure: status 400 body ..."
func (e *AuthRefreshError) Error() string {
	if e == nil {
		return ""
	}

	kind := "transient"
	if e.Permanent {
		kind = "permanent"
	}

	if e.Cause != nil {
		return fmt.Sprintf("anthropic token refresh %s failure: %s", kind, e.Cause.Error())
	}

	body := truncateRefreshErrorBody(e.Body, oauthRefreshBodySnippetLimit)
	if e.Code != "" {
		return fmt.Sprintf(
			"anthropic token refresh %s failure: status %d code %s body %s",
			kind,
			e.Status,
			e.Code,
			body,
		)
	}

	return fmt.Sprintf(
		"anthropic token refresh %s failure: status %d body %s",
		kind,
		e.Status,
		body,
	)
}

// Unwrap exposes the underlying transport or decode cause for error
// inspection.
//
// When the refresh failure came from an HTTP status response with no
// lower-level transport error, Unwrap returns nil.
//
// Example results:
//   - Transport timeout: [context.DeadlineExceeded]
//   - HTTP 400 invalid_grant response: nil
func (e *AuthRefreshError) Unwrap() error { return e.Cause }

// IsPermanentRefreshFailure reports whether err is a permanent Anthropic OAuth
// refresh failure that retrying will not resolve.
//
// Callers use this helper to stop retry loops immediately when the refresh
// token is revoked, expired, or rejected with a permanent OAuth error code.
//
// Example results:
//   - &AuthRefreshError{Permanent: true, Code: "invalid_grant"} => true
//   - &AuthRefreshError{Permanent: false, Status: 503} => false
//   - nil => false
func IsPermanentRefreshFailure(err error) bool {
	refreshErr, ok := errors.AsType[*AuthRefreshError](err)
	if ok {
		return refreshErr.Permanent
	}

	return false
}

type oauthRefreshResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope,omitempty"`
}

type oauthRefreshErrorPayload struct {
	Code  string          `json:"code"`
	Error json.RawMessage `json:"error"`
}

type oauthRefreshNestedError struct {
	Code string `json:"code"`
	Type string `json:"type"`
}

func resolveOAuthRefreshEndpoint() string {
	if override := strings.TrimSpace(os.Getenv(OAuthRefreshEndpointEnvVar)); override != "" {
		return override
	}

	return DefaultOAuthRefreshEndpoint
}

func isAuthRefreshLockDisabled() bool {
	value := strings.ToLower(strings.TrimSpace(os.Getenv(disableAuthRefreshLockEnvVar)))

	return value == "1" || value == "true" || value == "yes"
}

func refreshScopeForTokens(tokens *oauthcredentials.Tokens) string {
	if tokens != nil && len(tokens.Scopes) > 0 {
		scopes := make([]string, 0, len(tokens.Scopes))
		for _, scope := range tokens.Scopes {
			trimmed := strings.TrimSpace(scope)
			if trimmed != "" {
				scopes = append(scopes, trimmed)
			}
		}

		if len(scopes) > 0 {
			return strings.Join(scopes, " ")
		}
	}

	return oauthcredentials.InferenceScope
}

func buildOAuthRefreshRequest(
	ctx context.Context,
	endpoint string,
	previous *oauthcredentials.Tokens,
) (*http.Request, error) {
	if strings.TrimSpace(endpoint) == "" {
		endpoint = DefaultOAuthRefreshEndpoint
	}

	// A string-keyed map represents the fixed four-key OAuth JSON payload
	// without triggering static secret-struct marshaling false positives.
	bodyMap := map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": strings.TrimSpace(previous.RefreshToken),
		"client_id":     DefaultOAuthClientID,
		"scope":         refreshScopeForTokens(previous),
	}

	encoded, marshalErr := json.Marshal(bodyMap)
	if marshalErr != nil {
		return nil, &AuthRefreshError{
			Permanent: false,
			Status:    0,
			Code:      "",
			Body:      "",
			Cause:     fmt.Errorf("marshal oauth refresh request: %w", marshalErr),
		}
	}

	req, buildErr := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		endpoint,
		bytes.NewReader(encoded),
	)
	if buildErr != nil {
		return nil, &AuthRefreshError{
			Permanent: false,
			Status:    0,
			Code:      "",
			Body:      "",
			Cause:     fmt.Errorf("build oauth refresh request: %w", buildErr),
		}
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	return req, nil
}

func callOAuthRefreshEndpoint(
	ctx context.Context,
	httpClient *http.Client,
	endpoint string,
	previous *oauthcredentials.Tokens,
	now time.Time,
) (*oauthcredentials.Tokens, error) {
	if httpClient == nil {
		httpClient = &http.Client{
			Transport:     nil,
			CheckRedirect: nil,
			Jar:           nil,
			Timeout:       oauthRefreshHTTPTimeout,
		}
	}

	req, reqErr := buildOAuthRefreshRequest(ctx, endpoint, previous)
	if reqErr != nil {
		return nil, reqErr
	}

	resp, doErr := httpClient.Do(req)
	if doErr != nil {
		return nil, &AuthRefreshError{
			Permanent: false,
			Status:    0,
			Code:      "",
			Body:      "",
			Cause:     doErr,
		}
	}

	defer func() { _ = resp.Body.Close() }()

	respBytes, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, &AuthRefreshError{
			Permanent: false,
			Status:    resp.StatusCode,
			Code:      "",
			Body:      "",
			Cause:     fmt.Errorf("read oauth refresh response: %w", readErr),
		}
	}

	return parseOAuthRefreshResponse(resp.StatusCode, respBytes, previous, now)
}

func parseOAuthRefreshResponse(
	statusCode int,
	respBytes []byte,
	previous *oauthcredentials.Tokens,
	now time.Time,
) (*oauthcredentials.Tokens, error) {
	if statusCode != http.StatusOK {
		code := extractOAuthRefreshErrorCode(respBytes)

		return nil, &AuthRefreshError{
			Permanent: isPermanentOAuthRefreshError(statusCode, code),
			Status:    statusCode,
			Code:      code,
			Body:      string(respBytes),
			Cause:     nil,
		}
	}

	var parsed oauthRefreshResponse
	if unmarshalErr := json.Unmarshal(respBytes, &parsed); unmarshalErr != nil {
		return nil, &AuthRefreshError{
			Permanent: false,
			Status:    statusCode,
			Code:      "",
			Body:      "",
			Cause:     fmt.Errorf("decode oauth refresh response: %w", unmarshalErr),
		}
	}

	accessToken := strings.TrimSpace(parsed.AccessToken)
	if accessToken == "" {
		return nil, &AuthRefreshError{
			Permanent: false,
			Status:    statusCode,
			Code:      "empty_access_token",
			Body:      "",
			Cause:     errOAuthRefreshMissingAccessToken,
		}
	}

	refreshed := previous.Clone()
	refreshed.AccessToken = accessToken
	if rotated := strings.TrimSpace(parsed.RefreshToken); rotated != "" {
		refreshed.RefreshToken = rotated
	}

	if parsed.ExpiresIn > 0 {
		refreshed.ExpiresAt = now.Add(time.Duration(parsed.ExpiresIn) * time.Second).UnixMilli()
	} else {
		refreshed.ExpiresAt = 0
	}

	if scopeFields := strings.Fields(parsed.Scope); len(scopeFields) > 0 {
		refreshed.Scopes = scopeFields
	}

	return refreshed, nil
}

func extractOAuthRefreshErrorCode(body []byte) string {
	var payload oauthRefreshErrorPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}

	if code := strings.TrimSpace(payload.Code); code != "" {
		return code
	}

	if len(payload.Error) == 0 {
		return ""
	}

	var asString string
	if err := json.Unmarshal(payload.Error, &asString); err == nil {
		if trimmed := strings.TrimSpace(asString); trimmed != "" {
			return trimmed
		}
	}

	var nested oauthRefreshNestedError
	if err := json.Unmarshal(payload.Error, &nested); err != nil {
		return ""
	}

	if code := strings.TrimSpace(nested.Code); code != "" {
		return code
	}

	return strings.TrimSpace(nested.Type)
}

func isPermanentOAuthRefreshError(status int, code string) bool {
	switch oauthRefreshErrorCode(strings.ToLower(strings.TrimSpace(code))) {
	case oauthErrInvalidGrant, oauthErrUnauthorizedClient, oauthErrInvalidClient:
		return true
	}

	return status == http.StatusBadRequest || status == http.StatusUnauthorized
}

func truncateRefreshErrorBody(text string, limit int) string {
	trimmed := strings.TrimSpace(text)
	if limit <= 0 || len(trimmed) <= limit {
		return trimmed
	}

	return trimmed[:limit] + "..."
}

type profileFileStat struct {
	mtime int64
	size  int64
}

type unsavedProfileRefresh struct {
	tokens          *oauthcredentials.Tokens
	fileStat        profileFileStat
	diskFingerprint string
}

func readProfileDocumentFromFile(
	ctx context.Context,
	path string,
) (*oauthcredentials.Document, profileFileStat, error) {
	log := authLog()

	info, statErr := os.Stat(path)
	if statErr != nil {
		log.WarnContext(
			ctx,
			"adapter.claude.auth.refresh_stat_failed",
			"concern",
			"adapter.providers.anthropic.oauth",
			"path",
			path,
			"err",
			statErr.Error(),
		)

		return nil, profileFileStat{mtime: 0, size: 0}, fmt.Errorf(
			"stat profile credentials %s: %w",
			path,
			statErr,
		)
	}

	raw, readErr := os.ReadFile(path)
	if readErr != nil {
		return nil, profileFileStat{mtime: 0, size: 0}, fmt.Errorf(
			"read profile credentials %s: %w",
			path,
			readErr,
		)
	}

	var doc oauthcredentials.Document
	if unmarshalErr := json.Unmarshal(raw, &doc); unmarshalErr != nil {
		log.WarnContext(
			ctx,
			"adapter.claude.auth.refresh_parse_failed",
			"concern",
			"adapter.providers.anthropic.oauth",
			"path",
			path,
			"err",
			unmarshalErr.Error(),
		)

		return nil, profileFileStat{mtime: 0, size: 0}, fmt.Errorf(
			"parse profile credentials %s: %w",
			path,
			unmarshalErr,
		)
	}

	doc.AccountUUID = strings.TrimSpace(doc.AccountUUID)

	return &doc, profileFileStat{mtime: info.ModTime().UnixNano(), size: info.Size()}, nil
}

func (m *AuthManager) canRefreshNamedProfile() bool {
	return m.profile != "" &&
		m.profile != authprofile.DefaultProfile &&
		strings.TrimSpace(m.credentialsFile) != ""
}

func (m *AuthManager) refreshNamedProfileLocked(
	ctx context.Context,
	rejectedToken string,
) (string, error) {
	if !m.canRefreshNamedProfile() {
		return "", &AuthCredentialError{
			Message: expiredCredentialMessage(m.profile),
			Summary: nil,
		}
	}

	unlock, lockErr := m.acquireNamedProfileRefreshLock(ctx)
	if lockErr != nil {
		return "", lockErr
	}

	defer unlock()

	existingDoc, fileStat, readErr := m.readRefreshProfileDocLocked(ctx)
	if readErr != nil {
		return "", readErr
	}

	diskFingerprint := oauthcredentials.Fingerprint(existingDoc.ClaudeAIOauth)
	unsavedMatchesDisk := m.unsaved != nil &&
		fileStat == m.unsaved.fileStat &&
		diskFingerprint == m.unsaved.diskFingerprint
	if m.unsaved != nil && !unsavedMatchesDisk {
		m.unsaved = nil
	}

	if !unsavedMatchesDisk {
		if token, ok := m.adoptFreshProfileTokenLocked(
			ctx,
			existingDoc.ClaudeAIOauth,
			fileStat.mtime,
			rejectedToken,
		); ok {
			return token, nil
		}
	}

	existingTokens := existingDoc.ClaudeAIOauth
	if unsavedMatchesDisk {
		existingTokens = m.unsaved.tokens.Clone()
	}

	if existingTokens == nil || strings.TrimSpace(existingTokens.RefreshToken) == "" {
		m.cached = nil
		m.snapshot = emptyAuthCredentialSnapshot()
		m.unsaved = nil

		return "", &AuthCredentialError{
			Message: expiredCredentialMessage(m.profile),
			Summary: nil,
		}
	}

	refreshedTokens, refreshErr := m.exchangeRefreshTokenLocked(ctx, existingTokens)
	if refreshErr != nil {
		return "", refreshErr
	}

	return m.saveRefreshedProfileLocked(
		ctx,
		existingDoc.AccountUUID,
		existingTokens,
		refreshedTokens,
		fileStat,
		diskFingerprint,
	), nil
}

func (m *AuthManager) readRefreshProfileDocLocked(
	ctx context.Context,
) (*oauthcredentials.Document, profileFileStat, error) {
	existingDoc, fileStat, readErr := readProfileDocumentFromFile(ctx, m.credentialsFile)
	if readErr == nil {
		return existingDoc, fileStat, nil
	}

	log := authLog()
	log.WarnContext(
		ctx,
		"adapter.claude.auth.refresh_read_failed",
		"concern",
		"adapter.providers.anthropic.oauth",
		"component",
		"adapter",
		"subcomponent",
		"anthropic_auth",
		"profile",
		m.profile.String(),
		"err",
		readErr.Error(),
	)

	return nil, profileFileStat{mtime: 0, size: 0}, fmt.Errorf(
		"read Anthropic profile %s credentials: %w",
		m.profile,
		readErr,
	)
}

func (m *AuthManager) exchangeRefreshTokenLocked(
	ctx context.Context,
	existingTokens *oauthcredentials.Tokens,
) (*oauthcredentials.Tokens, error) {
	refreshedTokens, refreshErr := callOAuthRefreshEndpoint(
		ctx,
		m.httpClient,
		m.refreshURL,
		existingTokens,
		m.now(),
	)
	if refreshErr != nil {
		if IsPermanentRefreshFailure(refreshErr) {
			m.unsaved = nil
		}

		m.logRefreshFailure(ctx, refreshErr)

		return nil, refreshErr
	}

	if !oauthcredentials.HasInferenceScope(refreshedTokens) {
		authLog().WarnContext(
			ctx,
			"adapter.claude.auth.refresh_insufficient_scope",
			"concern",
			"adapter.providers.anthropic.oauth",
			"component",
			"adapter",
			"subcomponent",
			"anthropic_auth",
			"profile",
			m.profile.String(),
		)

		return nil, &AuthCredentialError{
			Message: insufficientScopeMessage(m.profile),
			Summary: nil,
		}
	}

	return refreshedTokens, nil
}

func (m *AuthManager) adoptFreshProfileTokenLocked(
	ctx context.Context,
	existingTokens *oauthcredentials.Tokens,
	fileMtime int64,
	rejectedToken string,
) (string, bool) {
	if existingTokens == nil ||
		strings.TrimSpace(existingTokens.AccessToken) == "" ||
		!oauthcredentials.HasInferenceScope(existingTokens) ||
		tokenExpired(existingTokens, m.now().Add(authRefreshSafetyWindow)) ||
		(rejectedToken != "" && existingTokens.AccessToken == rejectedToken) {
		return "", false
	}

	m.cacheProfileTokens(existingTokens, fileMtime)
	m.unsaved = nil
	m.lastRejectedToken = ""
	m.clearTokenRejection(existingTokens.AccessToken)

	authLog().InfoContext(
		ctx,
		"adapter.claude.auth.refresh_race_recovered",
		"concern",
		"adapter.providers.anthropic.oauth",
		"component",
		"adapter",
		"subcomponent",
		"anthropic_auth",
		"profile",
		m.profile.String(),
		"expires_at_ms",
		existingTokens.ExpiresAt,
		"fingerprint",
		oauthcredentials.Fingerprint(existingTokens),
	)

	return existingTokens.AccessToken, true
}

func (m *AuthManager) saveRefreshedProfileLocked(
	ctx context.Context,
	accountUUID string,
	existingTokens *oauthcredentials.Tokens,
	refreshedTokens *oauthcredentials.Tokens,
	previousStat profileFileStat,
	diskFingerprint string,
) string {
	updatedDoc := &oauthcredentials.Document{
		ClaudeAIOauth: refreshedTokens,
		AccountUUID:   accountUUID,
	}

	persisted := true
	savedMtime := previousStat.mtime
	writeErr := oauthcredentials.WriteProfileFile(m.credentialsFile, updatedDoc)
	if writeErr != nil {
		persisted = false
		authLog().ErrorContext(
			ctx,
			"adapter.claude.auth.refresh_save_failed",
			"concern",
			"adapter.providers.anthropic.oauth",
			"component",
			"adapter",
			"subcomponent",
			"anthropic_auth",
			"profile",
			m.profile.String(),
			"path",
			m.credentialsFile,
			"err",
			writeErr.Error(),
		)
	} else if info, statErr := os.Stat(m.credentialsFile); statErr == nil {
		savedMtime = info.ModTime().UnixNano()
	}

	m.cacheProfileTokens(refreshedTokens, savedMtime)
	if persisted {
		m.unsaved = nil
	} else {
		m.unsaved = &unsavedProfileRefresh{
			tokens:          refreshedTokens.Clone(),
			fileStat:        previousStat,
			diskFingerprint: diskFingerprint,
		}
	}

	m.lastRejectedToken = ""
	m.clearTokenRejection(refreshedTokens.AccessToken)

	authLog().InfoContext(
		ctx,
		"adapter.claude.auth.refreshed",
		"concern",
		"adapter.providers.anthropic.oauth",
		"component",
		"adapter",
		"subcomponent",
		"anthropic_auth",
		"profile",
		m.profile.String(),
		"expires_at_ms",
		refreshedTokens.ExpiresAt,
		"fingerprint",
		oauthcredentials.Fingerprint(refreshedTokens),
		"refresh_token_rotated",
		refreshedTokens.RefreshToken != existingTokens.RefreshToken,
		"persisted",
		persisted,
	)

	return refreshedTokens.AccessToken
}

func (m *AuthManager) cacheProfileTokens(
	tokens *oauthcredentials.Tokens,
	fileMtime int64,
) {
	metadata := oauthcredentials.NewMetadata(tokens, m.now(), fileMtime)
	m.cached = tokens.Clone()
	m.snapshot = authCredentialSnapshot{
		Source:              oauthcredentials.SourceFile,
		Label:               string(oauthcredentials.SourceFile),
		Fingerprint:         metadata.Fingerprint,
		ExpiresAt:           metadata.ExpiresAt,
		RefreshTokenPresent: metadata.RefreshTokenPresent,
		FileMtime:           fileMtime,
	}
}

func (m *AuthManager) clearTokenRejection(token string) {
	if token == "" {
		return
	}

	m.statesMu.Lock()
	defer m.statesMu.Unlock()

	delete(m.states, token)
}

func (m *AuthManager) unsavedProfileFileUnchanged() bool {
	if m.unsaved == nil {
		return false
	}

	info, err := os.Stat(m.credentialsFile)
	if err != nil {
		return false
	}

	if info.ModTime().UnixNano() != m.unsaved.fileStat.mtime ||
		info.Size() != m.unsaved.fileStat.size {
		return false
	}

	raw, readErr := os.ReadFile(m.credentialsFile)
	if readErr != nil {
		return false
	}

	var doc oauthcredentials.Document
	if unmarshalErr := json.Unmarshal(raw, &doc); unmarshalErr != nil {
		return false
	}

	return oauthcredentials.Fingerprint(doc.ClaudeAIOauth) == m.unsaved.diskFingerprint
}

func (m *AuthManager) acquireNamedProfileRefreshLock(ctx context.Context) (func(), error) {
	if isAuthRefreshLockDisabled() {
		return func() {}, nil
	}

	log := authLog()

	if err := os.MkdirAll(filepath.Dir(m.lockPath), 0o700); err != nil {
		log.WarnContext(
			ctx,
			"adapter.claude.auth.refresh_lock_mkdir_failed",
			"concern",
			"adapter.providers.anthropic.oauth",
			"profile",
			m.profile.String(),
			"lock_path",
			m.lockPath,
			"err",
			err.Error(),
		)

		return nil, fmt.Errorf("prepare anthropic auth lock directory: %w", err)
	}

	log.DebugContext(
		ctx,
		"adapter.claude.auth.refresh_lock_acquiring",
		"concern",
		"adapter.providers.anthropic.oauth",
		"component",
		"adapter",
		"subcomponent",
		"anthropic_auth",
		"profile",
		m.profile.String(),
		"lock_path",
		m.lockPath,
	)

	lock := flock.New(m.lockPath)
	lockCtx, cancel := context.WithTimeout(ctx, oauthRefreshLockTimeout)
	defer cancel()

	acquired, lockErr := lock.TryLockContext(lockCtx, oauthRefreshLockPoll)
	if lockErr != nil {
		log.WarnContext(
			ctx,
			"adapter.claude.auth.refresh_lock_failed",
			"concern",
			"adapter.providers.anthropic.oauth",
			"profile",
			m.profile.String(),
			"lock_path",
			m.lockPath,
			"err",
			lockErr.Error(),
		)

		return nil, fmt.Errorf("acquire anthropic auth lock: %w", lockErr)
	}

	if !acquired {
		log.WarnContext(
			ctx,
			"adapter.claude.auth.refresh_lock_timeout",
			"concern",
			"adapter.providers.anthropic.oauth",
			"profile",
			m.profile.String(),
			"lock_path",
			m.lockPath,
		)

		return nil, errAuthRefreshLockTimeout
	}

	log.InfoContext(
		ctx,
		"adapter.claude.auth.refresh_lock_acquired",
		"concern",
		"adapter.providers.anthropic.oauth",
		"component",
		"adapter",
		"subcomponent",
		"anthropic_auth",
		"profile",
		m.profile.String(),
		"lock_path",
		m.lockPath,
	)

	return func() { _ = lock.Unlock() }, nil
}

func (m *AuthManager) logRefreshFailure(ctx context.Context, err error) {
	level := slog.LevelWarn
	permanent := IsPermanentRefreshFailure(err)
	if permanent {
		level = slog.LevelError
	}

	status := 0
	code := ""
	if refreshErr, ok := errors.AsType[*AuthRefreshError](err); ok {
		status = refreshErr.Status
		code = refreshErr.Code
	}

	authLog().LogAttrs(
		ctx,
		level,
		"adapter.claude.auth.refresh_failed",
		slog.String("concern", "adapter.providers.anthropic.oauth"),
		slog.String("component", "adapter"),
		slog.String("subcomponent", "anthropic_auth"),
		slog.String("profile", m.profile.String()),
		slog.Bool("permanent", permanent),
		slog.Int("status", status),
		slog.String("code", code),
		slog.String("err", err.Error()),
	)
}
