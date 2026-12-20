package oauthlogin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"goodkind.io/clyde/internal/providers/antigravity/oauthcredentials"
)

const (
	// DefaultAuthEndpoint is Google's OAuth 2.0 authorization endpoint.
	DefaultAuthEndpoint = "https://accounts.google.com/o/oauth2/v2/auth"
	// DefaultTokenEndpoint is Google's OAuth 2.0 token exchange endpoint.
	// #nosec G101 -- public OAuth token endpoint URL, not a credential.
	DefaultTokenEndpoint = "https://oauth2.googleapis.com/token"
	// DefaultUserInfoEndpoint returns the signed-in Google account email.
	DefaultUserInfoEndpoint = "https://www.googleapis.com/oauth2/v2/userinfo"

	maxOAuthResponseBytes = 1 << 20
)

var (
	errInvalidAuthEndpoint = errors.New("authorization endpoint URL is invalid")
	errTokenExchangeStatus = errors.New("oauth token exchange returned an error status")
	errTokenExchangeBody   = errors.New("oauth token exchange returned invalid JSON")
	errMissingRefreshToken = errors.New(
		"oauth token exchange omitted refresh_token; revoke prior consent and sign in again",
	)
	errMissingAccessToken = errors.New("oauth token exchange omitted access_token")
	errUserInfoStatus     = errors.New("google userinfo returned an error status")
)

type tokenExchangeResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	IDToken      string `json:"id_token"`
}

type userInfoResponse struct {
	Email string `json:"email"`
}

// BuildAuthorizationURL constructs the Google OAuth consent URL with PKCE.
//
// The URL requests offline access and explicit consent so Google issues a
// refresh token bound to the configured OAuth client.
//
// Results:
//   - consent URL: encoded authorization URL ready for a browser.
//   - error: invalid endpoint URL or missing required OAuth inputs.
func BuildAuthorizationURL(
	authEndpoint string,
	clientID string,
	redirectURI string,
	state string,
	codeChallenge string,
	scopes []string,
) (string, error) {
	endpoint := strings.TrimSpace(authEndpoint)
	if endpoint == "" {
		endpoint = DefaultAuthEndpoint
	}

	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != schemeHTTP && parsed.Scheme != schemeHTTPS) ||
		parsed.Host == "" {
		return "", errInvalidAuthEndpoint
	}

	query := parsed.Query()
	query.Set("client_id", strings.TrimSpace(clientID))
	query.Set("redirect_uri", strings.TrimSpace(redirectURI))
	query.Set("response_type", "code")
	query.Set("scope", strings.Join(scopes, " "))
	query.Set("access_type", "offline")
	query.Set("prompt", "consent")
	query.Set("state", state)
	query.Set("code_challenge", codeChallenge)
	query.Set("code_challenge_method", "S256")
	parsed.RawQuery = query.Encode()

	return parsed.String(), nil
}

func exchangeAuthorizationCode(
	ctx context.Context,
	client *http.Client,
	tokenEndpoint string,
	clientID string,
	clientSecret string,
	redirectURI string,
	code string,
	codeVerifier string,
	now func() time.Time,
) (*oauthcredentials.Token, string, error) {
	form := url.Values{}
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("code", code)
	form.Set("code_verifier", codeVerifier)
	form.Set("grant_type", "authorization_code")
	form.Set("redirect_uri", redirectURI)

	request, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		tokenEndpoint,
		strings.NewReader(form.Encode()),
	)
	if err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.token_exchange_request_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return nil, "", fmt.Errorf("create OAuth token exchange request: %w", err)
	}

	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := client.Do(request)
	if err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.token_exchange_transport_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return nil, "", fmt.Errorf("exchange OAuth authorization code: %w", err)
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, maxOAuthResponseBytes))
	if err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.token_exchange_read_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return nil, "", fmt.Errorf("read OAuth token exchange response: %w", err)
	}

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.token_exchange_status_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"status",
			response.StatusCode,
		)

		return nil, "", fmt.Errorf("%w: HTTP %d", errTokenExchangeStatus, response.StatusCode)
	}

	return parseTokenExchangeResponse(ctx, body, now)
}

func parseTokenExchangeResponse(
	ctx context.Context,
	body []byte,
	now func() time.Time,
) (*oauthcredentials.Token, string, error) {
	var decoded tokenExchangeResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.token_exchange_decode_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return nil, "", errTokenExchangeBody
	}

	if strings.TrimSpace(decoded.AccessToken) == "" {
		return nil, "", errMissingAccessToken
	}

	if strings.TrimSpace(decoded.RefreshToken) == "" {
		return nil, "", errMissingRefreshToken
	}

	tokenType := strings.TrimSpace(decoded.TokenType)
	if tokenType == "" {
		tokenType = "Bearer"
	}

	var expiry time.Time
	if decoded.ExpiresIn > 0 {
		expiry = now().UTC().Add(time.Duration(decoded.ExpiresIn) * time.Second)
	}

	token := &oauthcredentials.Token{
		AccessToken:  decoded.AccessToken,
		TokenType:    tokenType,
		RefreshToken: decoded.RefreshToken,
		Expiry:       expiry,
	}

	return token, decoded.IDToken, nil
}

func fetchUserEmail(
	ctx context.Context,
	client *http.Client,
	userInfoEndpoint string,
	accessToken string,
) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, userInfoEndpoint, nil)
	if err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.userinfo_request_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("create Google userinfo request: %w", err)
	}

	request.Header.Set("Authorization", "Bearer "+accessToken)
	response, err := client.Do(request)
	if err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.userinfo_transport_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("fetch Google userinfo: %w", err)
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, maxOAuthResponseBytes))
	if err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.userinfo_read_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("read Google userinfo response: %w", err)
	}

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.userinfo_status_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"status",
			response.StatusCode,
		)

		return "", fmt.Errorf("%w: HTTP %d", errUserInfoStatus, response.StatusCode)
	}

	var decoded userInfoResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		slog.WarnContext(
			ctx,
			"antigravity.oauth_login.userinfo_decode_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("decode Google userinfo response: %w", err)
	}

	return strings.TrimSpace(decoded.Email), nil
}
