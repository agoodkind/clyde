// Package oauthcredentials reads the local Antigravity OAuth login.
package oauthcredentials

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"goodkind.io/clyde/internal/adapter/antigravity"
	"goodkind.io/clyde/internal/authprofile"
)

const (
	// CLITokenFile is the Antigravity CLI token path relative to the home
	// directory.
	// #nosec G101 -- this is a local file path, not a credential value.
	CLITokenFile = ".gemini/antigravity-cli/antigravity-oauth-token"
	// DesktopTokenFile is the Antigravity desktop token path relative to the
	// home directory.
	DesktopTokenFile = ".gemini/jetski-standalone-oauth-token"
)

var errMissingCredentials = errors.New(
	"antigravity credentials are missing; sign in to Antigravity",
)

var (
	errInvalidCredentialJSON = errors.New("invalid Antigravity credential JSON")
	errMissingOAuthTokens    = errors.New(
		"antigravity credential is missing OAuth tokens; sign in to Antigravity",
	)
)

// Store reads one Antigravity credential location. An absent item returns a
// nil document.
type Store interface {
	Source() string
	Read(ctx context.Context) (*Document, error)
}

// Source reads the Antigravity credentials in order of precedence.
type Source struct {
	stores []Store
}

var _ antigravity.CredentialSource = (*Source)(nil)

// SourceOptions configures ordered Antigravity credential lookup.
type SourceOptions struct {
	ConfiguredFile string
	Platform       string
	StateDir       string
	ClientID       string
	Profile        authprofile.ProfileID
}

// NewSource resolves the local Keychain and token file locations.
//
// On macOS, the source checks Keychain before reading local token files.
//
// Results:
//   - source: ordered credential reader for the current operating system.
//   - error: home directory lookup failed for a relative or default path.
func NewSource(configuredFile string) (*Source, error) {
	return NewSourceWithPlatform(configuredFile, runtime.GOOS)
}

// NewSourceWithPlatform resolves Keychain and file locations for an explicit
// platform.
//
// Passing "linux" skips the macOS Keychain store during cross-platform tests.
//
// Results:
//   - source: ordered credential reader for the requested platform.
//   - error: home directory lookup failed for default or tilde paths.
func NewSourceWithPlatform(configuredFile string, platform string) (*Source, error) {
	return NewSourceWithOptions(SourceOptions{
		ConfiguredFile: configuredFile,
		Platform:       platform,
		StateDir:       "",
		ClientID:       "",
		Profile:        "",
	})
}

// NewSourceWithOptions resolves Clyde-managed, Keychain, and file stores.
//
// When a state directory is provided for the default profile, Clyde checks its
// managed token file before reading Keychain or provider-owned token files.
// Named profiles read only their own managed profile file and never fall back
// to Keychain or provider-owned token files.
//
// Results:
//   - source: ordered credential reader honoring configured precedence.
//   - error: invalid profile, missing state dir, or home lookup error.
func NewSourceWithOptions(options SourceOptions) (*Source, error) {
	profile, err := resolveProfile(options.Profile)
	if err != nil {
		return nil, err
	}

	if profile != authprofile.DefaultProfile {
		managed, storeErr := NewManagedProfileStore(options.StateDir, profile, options.ClientID)
		if storeErr != nil {
			return nil, storeErr
		}

		return &Source{stores: []Store{managed}}, nil
	}

	platform := strings.TrimSpace(options.Platform)
	if platform == "" {
		platform = runtime.GOOS
	}

	var stores []Store
	if strings.TrimSpace(options.StateDir) != "" {
		stores = append(stores, NewManagedStore(options.StateDir, options.ClientID))
	}

	if platform == "darwin" {
		stores = append(stores, keychainStore{run: runSecurity})
	}

	configuredFile := options.ConfiguredFile
	if configuredFile != "" && configuredFile != "~" && !strings.HasPrefix(configuredFile, "~/") {
		stores = append(stores, fileStore{path: filepath.Clean(configuredFile)})

		return &Source{stores: stores}, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		wrapped := fmt.Errorf("resolve home directory for Antigravity credentials: %w", err)
		slog.Warn(
			"antigravity.credential_source.home_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"err",
			wrapped,
		)

		return nil, wrapped
	}

	if configuredFile != "" {
		stores = append(stores, fileStore{path: ResolveDirectory(home, configuredFile)})
	} else {
		stores = append(
			stores,
			fileStore{path: filepath.Join(home, CLITokenFile)},
			fileStore{path: filepath.Join(home, DesktopTokenFile)},
		)
	}

	return &Source{stores: stores}, nil
}

// ResolveDirectory expands a configured path against home or returns the
// default Antigravity directory.
//
// Paths clean redundant separators before file reads run.
//
// Results:
//   - default path: <home>/.gemini when the configured string is empty.
//   - expanded path: cleaned absolute path when tilde or explicit path is set.
func ResolveDirectory(home, configured string) string {
	if configured == "" {
		return filepath.Join(home, ".gemini")
	}

	if configured == "~" {
		return filepath.Clean(home)
	}

	if relative, ok := strings.CutPrefix(configured, "~/"); ok {
		return filepath.Join(home, relative)
	}

	return filepath.Clean(configured)
}

// Source returns the provider label for Antigravity OAuth credentials.
//
// AuthManager includes this label in credential read errors.
//
// Results:
//   - label: always returns "Antigravity".
func (s *Source) Source() string { return "Antigravity" }

// Read returns the first available Antigravity credential.
//
// On macOS, Read checks Keychain before configured or default token files.
//
// Results:
//   - credential: access token, refresh token, expiry, and SHA-256 digest.
//   - error: missing login, canceled context, or unreadable payload.
func (s *Source) Read(ctx context.Context) (antigravity.Credential, error) {
	document, source, err := ReadCandidates(ctx, s.stores)
	if err != nil {
		wrapped := fmt.Errorf("read Antigravity credential source: %w", err)
		slog.ErrorContext(
			ctx,
			"antigravity.credential_source.read_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"err",
			wrapped,
		)

		return antigravity.Credential{}, wrapped
	}

	return antigravity.Credential{
		AccessToken:  document.Token.AccessToken,
		RefreshToken: document.Token.RefreshToken,
		ExpiresAt:    document.Token.Expiry,
		Fingerprint:  Fingerprint(source, *document),
		LoginID:      loginID(source, *document),
	}, nil
}

// The document fingerprint detects edits to the stored token. A separate
// login identifier lets the adapter recognize the account after a renewal.
func loginID(source string, document Document) string {
	identity := strings.ToLower(strings.TrimSpace(document.Email))
	if identity == "" {
		identity = document.Token.RefreshToken
	}

	if identity == "" {
		return Fingerprint(source, document)
	}

	digest := sha256.Sum256([]byte(source + "\x00" + document.ClientIDSHA256 + "\x00" + identity))

	return hex.EncodeToString(digest[:])
}

// ReadCandidates queries stores in order until one returns a document or fails.
//
// A missing Keychain item returns a nil document so file stores still run.
//
// Results:
//   - document and location: first non-nil login payload and its store label.
//   - error: context cancellation, store read failure, or missing credentials.
func ReadCandidates(ctx context.Context, stores []Store) (*Document, string, error) {
	for _, store := range stores {
		if err := ctx.Err(); err != nil {
			wrapped := fmt.Errorf("read Antigravity credential source canceled: %w", err)
			slog.WarnContext(
				ctx,
				"antigravity.credential_source.read_canceled",
				"concern",
				"adapter.providers.antigravity.oauth",
				"err",
				wrapped,
			)

			return nil, "", wrapped
		}

		document, err := store.Read(ctx)
		if err != nil {
			wrapped := fmt.Errorf("read Antigravity credentials from %s: %w", store.Source(), err)
			slog.WarnContext(
				ctx,
				"antigravity.credential_source.read_failed",
				"concern",
				"adapter.providers.antigravity.oauth",
				"source",
				store.Source(),
				"err",
				wrapped,
			)

			return nil, "", wrapped
		}

		if document != nil {
			return document, store.Source(), nil
		}
	}

	return nil, "", errMissingCredentials
}

// Inspect returns the first available Antigravity login document and label.
//
// Callers use this method to report credential status without exposing
// secret token values.
//
// Results:
//   - document and location: parsed login payload and matching store label.
//   - error: missing login, canceled context, or unreadable payload.
func (s *Source) Inspect(ctx context.Context) (*Document, string, error) {
	document, source, err := ReadCandidates(ctx, s.stores)
	if err != nil {
		wrapped := fmt.Errorf("inspect Antigravity credential source: %w", err)
		slog.WarnContext(
			ctx,
			"antigravity.credential_source.inspect_failed",
			"concern",
			"adapter.providers.antigravity.oauth",
			"err",
			wrapped,
		)

		return nil, "", wrapped
	}

	return document, source, nil
}

// Document is the stored Antigravity OAuth login.
type Document struct {
	Token          *Token `json:"token"`
	AuthMethod     string `json:"auth_method"`
	IDToken        string `json:"id_token,omitempty"`
	ClientIDSHA256 string `json:"client_id_sha256,omitempty"`
	Email          string `json:"email,omitempty"`
	ProjectID      string `json:"project_id,omitempty"`
}

// Token is the stored OAuth access and refresh token pair.
type Token struct {
	AccessToken  string    `json:"access_token"`
	TokenType    string    `json:"token_type"`
	RefreshToken string    `json:"refresh_token"`
	Expiry       time.Time `json:"expiry"`
}

func parseDocument(data []byte) (*Document, error) {
	var document Document
	if err := json.Unmarshal(data, &document); err != nil {
		// The decoder can include credential data in its error text.
		return nil, errInvalidCredentialJSON
	}

	if document.Token == nil ||
		(document.Token.AccessToken == "" && document.Token.RefreshToken == "") {
		return nil, errMissingOAuthTokens
	}

	return &document, nil
}

// Fingerprint computes a SHA-256 digest of a credential source and document.
//
// AuthManager compares digests to detect re-authentication without logging.
//
// Results:
//   - digest: 64-character lowercase hexadecimal SHA-256 string.
func Fingerprint(source string, document Document) string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%q %q %q", source, document.AuthMethod, document.IDToken)
	if document.Token != nil {
		token := document.Token
		expiry := token.Expiry.UTC().Format(time.RFC3339Nano)
		_, _ = fmt.Fprintf(
			hash,
			" %q %q %q %q",
			token.AccessToken,
			token.TokenType,
			token.RefreshToken,
			expiry,
		)
	}

	return hex.EncodeToString(hash.Sum(nil))
}
