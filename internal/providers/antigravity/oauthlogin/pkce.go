// Package oauthlogin runs browser and manual Google OAuth login flows for
// Antigravity accounts.
package oauthlogin

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"log/slog"
)

const randomTokenBytes = 32

// GenerateState creates a 32-byte random URL-safe OAuth state parameter.
//
// Callers bind the returned string to the authorization request and verify
// it on the OAuth callback to reject cross-site request forgery.
//
// Results:
//   - state value: base64url-encoded random string without padding.
//   - error: operating system random source read failure.
func GenerateState() (string, error) {
	raw := make([]byte, randomTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		slog.Warn(
			"antigravity.oauth_login.state_entropy_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", fmt.Errorf("generate OAuth state: %w", err)
	}

	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// GeneratePKCE creates a S256 PKCE verifier and matching challenge pair.
//
// The challenge travels in the authorization URL and the verifier travels in
// the back-channel token exchange request.
//
// Results:
//   - verifier and challenge: base64url strings using SHA-256 hashing.
//   - error: operating system random source read failure.
func GeneratePKCE() (string, string, error) {
	raw := make([]byte, randomTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		slog.Warn(
			"antigravity.oauth_login.pkce_entropy_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
		)

		return "", "", fmt.Errorf("generate PKCE verifier: %w", err)
	}

	verifier := base64.RawURLEncoding.EncodeToString(raw)
	digest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])

	return verifier, challenge, nil
}
